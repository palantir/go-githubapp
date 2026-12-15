// Copyright 2026 Palantir Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package appconfig

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/google/go-github/v93/github"
	"github.com/gregjones/httpcache"
	"github.com/palantir/go-githubapp/githubapp"
	"github.com/rcrowley/go-metrics"
)

type fileTransport func(*http.Request) (*http.Response, error)

func (transport fileTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func fileClient(test *testing.T, transport fileTransport) *github.Client {
	test.Helper()
	client, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		test.Fatal(err)
	}
	return client
}

func contents(req *http.Request, value string) (*http.Response, error) {
	body := fmt.Sprintf(`{"type":"file","encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(value)))
	return &http.Response{Request: req, StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

func testFileCache(test *testing.T, mode string) *FileReadCache {
	test.Helper()
	cache, err := NewFileReadCache(FileReadCacheConfig{Mode: mode, TTL: 5 * time.Second}, time.Minute, metrics.NewRegistry())
	if err != nil {
		test.Fatal(err)
	}
	if cache != nil {
		test.Cleanup(cache.Close)
	}
	return cache
}

func TestFileReadModes(test *testing.T) {
	for _, mode := range []string{"off", "coalesce", "serve"} {
		test.Run(mode, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				cache := testFileCache(test, mode)
				loader := NewInstallationLoader([]string{"file"}, cache)
				var calls atomic.Int32
				block := make(chan struct{})
				client := fileClient(test, func(req *http.Request) (*http.Response, error) {
					calls.Add(1)
					select {
					case <-block:
						return contents(req, "ok")
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				})
				results := make(chan error, 20)
				read := func(ctx context.Context) {
					config, err := loader.LoadConfig(ctx, client, "org", "repo", "main")
					if err == nil && string(config.Content) != "ok" {
						err = fmt.Errorf("unexpected content %q", config.Content)
					}
					results <- err
				}
				leader, cancelLeader := context.WithCancel(test.Context())
				waiter, cancelWaiter := context.WithCancel(test.Context())
				go read(leader)
				synctest.Wait()
				go read(waiter)
				for range 18 {
					go read(test.Context())
				}
				synctest.Wait()
				cancelLeader()
				cancelWaiter()
				for range 2 {
					if err := <-results; !errors.Is(err, context.Canceled) {
						test.Fatalf("canceled read: %v", err)
					}
				}
				close(block)
				for range 18 {
					if err := <-results; err != nil {
						test.Fatal(err)
					}
				}
				read(test.Context())
				if err := <-results; err != nil {
					test.Fatal(err)
				}
				want := map[string]int32{"off": 21, "coalesce": 2, "serve": 1}[mode]
				if cache != nil && (cache.joins.Count() != 19 || cache.fetches.Count() != int64(want)) {
					test.Fatalf("got %d joins, %d fetches", cache.joins.Count(), cache.fetches.Count())
				}
				if calls.Load() != want {
					test.Fatalf("got %d HTTP requests, want %d", calls.Load(), want)
				}
			})
		})
	}
}

func TestFileReadFixedExpiryAndIsolation(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		cache := testFileCache(test, "serve")
		loader := NewInstallationLoader([]string{"file"}, cache)
		var calls atomic.Int32
		transport := func(req *http.Request) (*http.Response, error) {
			return contents(req, fmt.Sprint(calls.Add(1)))
		}
		client := fileClient(test, transport)
		read := func(reader *Loader, client *github.Client, owner, repo, ref, path, want string) Config {
			test.Helper()
			var config Config
			data, exists, err := reader.readFile(test.Context(), client, owner, repo, ref, path, &config)
			if err != nil || !exists || string(data) != want {
				test.Fatalf("got %q, %t, %v; want %q", data, exists, err, want)
			}
			config.Content = data
			return config
		}
		first := read(loader, client, "org", "repo", "main", "file", "1")
		first.Content[0] = 'x'
		time.Sleep(5*time.Second - time.Nanosecond)
		read(loader, client, "org", "repo", "main", "file", "1")
		time.Sleep(time.Nanosecond)
		read(loader, client, "org", "repo", "main", "file", "2")
		first.Invalidate()
		read(loader, client, "org", "repo", "main", "file", "2")
		read(loader, fileClient(test, transport), "org", "repo", "main", "file", "3")
		read(loader, client, "other", "repo", "main", "file", "4")
		read(loader, client, "org", "other", "main", "file", "5")
		read(loader, client, "org", "repo", "refs/heads/main", "file", "6")
		read(loader, client, "org", "repo", "main", "FILE", "7")
		read(NewLoader(nil), client, "org", "repo", "main", "file", "8")
		read(loader.Fresh(), client, "org", "repo", "main", "file", "9")
		read(loader, client, "org", "repo", "main", "file", "10")
	})
}

func TestFreshReadFencesEarlierFlight(test *testing.T) {
	cache := testFileCache(test, "serve")
	loader := NewInstallationLoader([]string{"file"}, cache)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	client := fileClient(test, func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return contents(req, "old")
		}
		return contents(req, "new")
	})
	read := func(reader *Loader) string {
		config, err := reader.LoadConfig(test.Context(), client, "org", "repo", "main")
		if err != nil {
			test.Error(err)
		}
		return string(config.Content)
	}
	first := make(chan string, 1)
	go func() { first <- read(loader) }()
	<-started
	if read(loader.Fresh()) != "new" || read(loader) != "new" {
		test.Error("fresh read joined the old flight")
	}
	close(release)
	if <-first != "old" || read(loader) != "new" || calls.Load() != 3 {
		test.Fatal("late fill replaced the newer generation")
	}
}

func TestFileReadShutdownAndTimeout(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		cache := testFileCache(test, "coalesce")
		loader := NewInstallationLoader([]string{"file"}, cache)
		ctx := test.Context()
		client := fileClient(test, func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		read := func() error {
			_, _, err := loader.readFile(ctx, client, "org", "repo", "main", "file", &Config{})
			return err
		}
		if err := read(); !errors.Is(err, context.DeadlineExceeded) {
			test.Fatalf("timeout: %v", err)
		}
		result := make(chan error, 1)
		go func() { result <- read() }()
		synctest.Wait()
		cache.Close()
		if err := <-result; !errors.Is(err, context.Canceled) || !errors.Is(read(), context.Canceled) {
			test.Fatalf("shutdown: %v", err)
		}
	})
}

func TestFileReadAdmission(test *testing.T) {
	loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "serve"))
	ctx := test.Context()
	statuses := []int{404, 403, 500, 304, 200}
	var calls atomic.Int32
	client := fileClient(test, func(req *http.Request) (*http.Response, error) {
		status := statuses[calls.Add(1)-1]
		if status == 200 {
			return contents(req, "")
		}
		return errorResponse(req, status, "failed")
	})
	for _, status := range append(statuses, 200) {
		_, exists, err := loader.readFile(ctx, client, "org", "repo", "main", "file", &Config{})
		if exists != (status == 200) || (err != nil) != (status != 404 && status != 200) {
			test.Fatalf("status %d: exists=%t, err=%v", status, exists, err)
		}
	}
	if calls.Load() != 5 {
		test.Fatalf("got %d HTTP requests", calls.Load())
	}
}

func TestFileReadBounds(test *testing.T) {
	cache := testFileCache(test, "serve")
	add := func(path string, size int) {
		key := fileKey{path: path}
		file := &cachedFile{content: make([]byte, size), expires: time.Now().Add(time.Minute)}
		cache.pending[key] = file
		cache.finish(key, file)
	}
	for index := range defaultMaxFileEntries {
		add(strconv.Itoa(index), 1)
	}
	cache.entries.Get(fileKey{path: "0"})
	add("next", 1)
	if cache.entries.Len() != defaultMaxFileEntries || cache.entries.Contains(fileKey{path: "1"}) {
		test.Fatal("did not evict least recently used entry")
	}
	add("full", defaultMaxFileBytes)
	add("oversized", defaultMaxFileBytes+1)
	if cache.entries.Len() != 1 || !cache.entries.Contains(fileKey{path: "full"}) || cache.bytes != defaultMaxFileBytes {
		test.Fatal("incorrect size-based eviction")
	}
	if cache.resident.Value() != defaultMaxFileBytes || cache.evictions.Count() != defaultMaxFileEntries+1 {
		test.Fatal("incorrect cache accounting")
	}
}

func TestConfiguredFileReadBounds(test *testing.T) {
	for _, scenario := range []struct {
		name    string
		entries int
		size    int
	}{
		{"entry count", 2, 0},
		{"content bytes", 0, 6},
		{"both", 2, 6},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			cfg := FileReadCacheConfig{
				Mode: "serve", TTL: time.Minute,
				MaxEntries: scenario.entries, MaxSize: datasize.ByteSize(scenario.size),
			}
			cache, err := NewFileReadCache(cfg, time.Minute, metrics.NewRegistry())
			if err != nil {
				test.Fatal(err)
			}
			test.Cleanup(cache.Close)
			loader := NewInstallationLoader([]string{"file"}, cache, WithRemoteRefParser(nil))
			var calls atomic.Int32
			client := fileClient(test, func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return contents(req, req.URL.Query().Get("ref"))
			})
			read := func(ref string, wantCalls int32) {
				test.Helper()
				config, err := loader.LoadConfig(test.Context(), client, "org", "repo", ref)
				if err != nil || string(config.Content) != ref || calls.Load() != wantCalls {
					test.Fatalf("read %q: got %q, %v, %d requests; want %d", ref, config.Content, err, calls.Load(), wantCalls)
				}
			}
			read("one", 1)
			read("two", 2)
			read("one", 2)
			read("new", 3)
			read("one", 3)
			read("two", 4)
			if cache.evictions.Count() != 2 || cache.resident.Value() != 6 {
				test.Fatal("incorrect eviction or byte accounting")
			}
			if scenario.size > 0 {
				read("oversized", 5)
				read("oversized", 6)
				read("one", 6)
				read("two", 6)
				read("exact6", 7)
				read("exact6", 7)
				if cache.evictions.Count() != 4 || cache.resident.Value() != 6 {
					test.Fatal("expected both smaller files to be evicted")
				}
			}
		})
	}
}

func TestSharedReadPanicReachesCallersAndAllowsRetry(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "serve"))
		release := make(chan struct{})
		failure := errors.New("read failed")
		var calls atomic.Int32
		client := fileClient(test, func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-release
				panic(failure)
			}
			return contents(req, "ok")
		})
		recovered := make(chan any, 2)
		for range 2 {
			go func() {
				defer func() { recovered <- recover() }()
				_, _ = loader.LoadConfig(test.Context(), client, "org", "repo", "main")
			}()
		}
		synctest.Wait()
		close(release)
		for range 2 {
			if got := <-recovered; got != failure {
				test.Fatalf("got panic %v, want %v", got, failure)
			}
		}
		config, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
		if err != nil || string(config.Content) != "ok" || calls.Load() != 2 {
			test.Fatalf("retry: got %q, %v, %d requests", config.Content, err, calls.Load())
		}
	})
}

func TestCachedOwnerDefaultDoesNotHideNewLocalFile(test *testing.T) {
	cache := testFileCache(test, "serve")
	var locals, metadata, defaults int
	client := fileClient(test, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/org/repo/contents/.github/file":
			locals++
			if locals < 3 {
				return errorResponse(req, 404, "missing")
			}
			return contents(req, "override")
		case "/repos/org/.github":
			metadata++
			return (&SavedResponse{Status: 200, Body: `{"name":".github","default_branch":"trunk"}`}).Response(req), nil
		case "/repos/org/.github/contents/file":
			defaults++
			return contents(req, "default")
		}
		return nil, fmt.Errorf("unexpected path %s", req.URL.Path)
	})
	loader := NewInstallationLoader([]string{".github/file"}, cache)
	for _, want := range []string{"default", "default", "override"} {
		ctx := test.Context()
		config, err := loader.LoadConfig(ctx, client, "org", "repo", "main")
		if err != nil || string(config.Content) != want {
			test.Fatalf("got %+v, %v; want %s", config, err, want)
		}
	}
	if locals != 3 || metadata != 2 || defaults != 1 {
		test.Fatalf("got %d local checks, %d metadata requests, %d default reads", locals, metadata, defaults)
	}
}

func TestExpiryRevalidatesOverHTTP(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "serve"))
		transport := httpcache.NewMemoryCacheTransport()
		calls := 0
		transport.Transport = fileTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return (&SavedResponse{Status: 200, Headers: map[string]string{"ETag": `"v1"`, "Cache-Control": "no-cache"}, Body: `{"type":"file","encoding":"base64","content":"b2s="}`}).Response(req), nil
			}
			if req.Header.Get("If-None-Match") != `"v1"` {
				return nil, errors.New("expected conditional revalidation")
			}
			return (&SavedResponse{Status: 304}).Response(req), nil
		})
		client := fileClient(test, transport.RoundTrip)
		for _, delay := range []time.Duration{0, time.Second, 4 * time.Second, time.Second} {
			time.Sleep(delay)
			ctx := test.Context()
			data, _, err := loader.readFile(ctx, client, "org", "repo", "main", "file", &Config{})
			if err != nil || string(data) != "ok" {
				test.Fatalf("got %q, %v", data, err)
			}
		}
		if calls != 2 {
			test.Fatalf("got %d requests, want initial GET and one 304", calls)
		}
	})
}

func TestCachedRemoteUsesEffectiveClient(test *testing.T) {
	cache := testFileCache(test, "serve")
	var calls atomic.Int32
	transport := func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if strings.HasPrefix(req.URL.Path, "/repos/remote/") {
			return contents(req, "shared")
		}
		return contents(req, "remote: remote/config\npath: config.yml\nref: main")
	}
	creator := &testClientCreator{client: fileClient(test, transport)}
	installations := &testInstallationsService{installation: githubapp.Installation{ID: 1}}
	loader := NewInstallationLoader([]string{"config.yml"}, cache, WithPrivateRemotes(creator, installations))
	client := fileClient(test, transport)
	for index, repo := range []string{"first", "second", "first", "second"} {
		ctx := test.Context()
		config, err := loader.LoadConfig(ctx, client, "org", repo, "main")
		if err != nil || string(config.Content) != "shared" || !config.IsRemote || config.Source != "remote/config@main" {
			test.Fatalf("got %+v, %v", config, err)
		}
		if index == 2 {
			if calls.Load() != 3 {
				test.Fatalf("got %d requests, want two pointers and one shared file", calls.Load())
			}
			creator.client = fileClient(test, transport)
		}
	}
	if calls.Load() != 4 || installations.calls != 4 {
		test.Errorf("got %d requests and %d installation lookups", calls.Load(), installations.calls)
	}
}
