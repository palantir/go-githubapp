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
	"sync"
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
	for _, scenario := range []struct {
		mode         string
		wantRequests int32
		wantJoins    int64
		wantHits     int64
	}{
		{mode: "off", wantRequests: 21},
		{mode: "coalesce", wantRequests: 2, wantJoins: 19},
		{mode: "serve", wantRequests: 1, wantJoins: 19, wantHits: 1},
	} {
		test.Run(scenario.mode, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				cache := testFileCache(test, scenario.mode)
				loader := NewInstallationLoader([]string{"file"}, cache)
				var calls atomic.Int32
				release := make(chan struct{})
				client := fileClient(test, func(req *http.Request) (*http.Response, error) {
					calls.Add(1)
					<-release
					return contents(req, "ok")
				})
				read := func() {
					config, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
					if err != nil || string(config.Content) != "ok" {
						test.Errorf("read: got %q, %v; want ok", config.Content, err)
					}
				}
				var readers sync.WaitGroup
				for range 20 {
					readers.Go(read)
				}
				synctest.Wait()
				close(release)
				readers.Wait()
				read()

				if got := calls.Load(); got != scenario.wantRequests {
					test.Errorf("HTTP requests: got %d, want %d", got, scenario.wantRequests)
				}
				if cache != nil {
					if got := cache.fetches.Count(); got != int64(scenario.wantRequests) {
						test.Errorf("fetches: got %d, want %d", got, scenario.wantRequests)
					}
					if got := cache.joins.Count(); got != scenario.wantJoins {
						test.Errorf("joins: got %d, want %d", got, scenario.wantJoins)
					}
					if got := cache.hits.Count(); got != scenario.wantHits {
						test.Errorf("hits: got %d, want %d", got, scenario.wantHits)
					}
				}
			})
		})
	}
}

func TestFileReadCancellation(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "coalesce"))
		var calls atomic.Int32
		release := make(chan struct{})
		client := fileClient(test, func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			select {
			case <-release:
				return contents(req, "ok")
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})
		start := func(ctx context.Context) <-chan error {
			result := make(chan error, 1)
			go func() {
				config, err := loader.LoadConfig(ctx, client, "org", "repo", "main")
				if err == nil && string(config.Content) != "ok" {
					err = fmt.Errorf("unexpected content %q", config.Content)
				}
				result <- err
			}()
			return result
		}
		leader, cancelLeader := context.WithCancel(test.Context())
		waiter, cancelWaiter := context.WithCancel(test.Context())
		first := start(leader)
		synctest.Wait()
		second := start(waiter)
		remaining := start(test.Context())
		synctest.Wait()
		cancelLeader()
		if err := <-first; !errors.Is(err, context.Canceled) {
			test.Errorf("leader: got %v, want context canceled", err)
		}
		cancelWaiter()
		if err := <-second; !errors.Is(err, context.Canceled) {
			test.Errorf("waiter: got %v, want context canceled", err)
		}
		close(release)
		if err := <-remaining; err != nil {
			test.Fatal(err)
		}
		if got := calls.Load(); got != 1 {
			test.Fatalf("got %d HTTP requests, want 1", got)
		}
	})
}

func TestFileReadKeyIsolation(test *testing.T) {
	for _, scenario := range []struct {
		name                   string
		owner, repo, ref, path string
		newClient              bool
		wantRequests           int32
	}{
		{"same key", "org", "repo", "main", "file", false, 1},
		{"client", "org", "repo", "main", "file", true, 2},
		{"owner", "other", "repo", "main", "file", false, 2},
		{"repository", "org", "other", "main", "file", false, 2},
		{"full ref", "org", "repo", "refs/heads/main", "file", false, 2},
		{"ref case", "org", "repo", "MAIN", "file", false, 2},
		{"empty ref", "org", "repo", "", "file", false, 2},
		{"path case", "org", "repo", "main", "FILE", false, 2},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			cache := testFileCache(test, "serve")
			var calls atomic.Int32
			transport := func(req *http.Request) (*http.Response, error) {
				return contents(req, fmt.Sprint(calls.Add(1)))
			}
			client := fileClient(test, transport)
			original := NewInstallationLoader([]string{"file"}, cache)
			first, err := original.LoadConfig(test.Context(), client, "org", "repo", "main")
			if err != nil || string(first.Content) != "1" {
				test.Fatalf("initial read: got %q, %v", first.Content, err)
			}
			first.Content[0] = 'x'
			if scenario.newClient {
				client = fileClient(test, transport)
			}
			loader := NewInstallationLoader([]string{scenario.path}, cache)
			config, err := loader.LoadConfig(test.Context(), client, scenario.owner, scenario.repo, scenario.ref)
			if err != nil || string(config.Content) != fmt.Sprint(scenario.wantRequests) || calls.Load() != scenario.wantRequests {
				test.Fatalf("got %q, %v, %d requests; want %d requests", config.Content, err, calls.Load(), scenario.wantRequests)
			}
		})
	}
}

func TestFileReadBypass(test *testing.T) {
	for _, scenario := range []struct {
		name      string
		reader    func(*Loader) *Loader
		wantAfter string
	}{
		{"unscoped", func(*Loader) *Loader { return NewLoader([]string{"file"}) }, "1"},
		{"fresh", (*Loader).Fresh, "3"},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "serve"))
			var calls atomic.Int32
			client := fileClient(test, func(req *http.Request) (*http.Response, error) {
				return contents(req, fmt.Sprint(calls.Add(1)))
			})
			read := func(reader *Loader, want string) {
				test.Helper()
				config, err := reader.LoadConfig(test.Context(), client, "org", "repo", "main")
				if err != nil || string(config.Content) != want {
					test.Fatalf("got %q, %v; want %q", config.Content, err, want)
				}
			}
			read(loader, "1")
			read(scenario.reader(loader), "2")
			read(loader, scenario.wantAfter)
		})
	}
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
	for _, scenario := range []struct {
		name         string
		status       int
		wantExists   bool
		wantErr      bool
		wantNext     string
		wantRequests int32
	}{
		{name: "empty file", status: http.StatusOK, wantExists: true, wantRequests: 1},
		{name: "missing file", status: http.StatusNotFound, wantNext: "fixed", wantRequests: 2},
		{name: "permission denied", status: http.StatusForbidden, wantErr: true, wantNext: "fixed", wantRequests: 2},
		{name: "server error", status: http.StatusInternalServerError, wantErr: true, wantNext: "fixed", wantRequests: 2},
		{name: "bare 304", status: http.StatusNotModified, wantErr: true, wantNext: "fixed", wantRequests: 2},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "serve"))
			var calls atomic.Int32
			client := fileClient(test, func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) > 1 {
					return contents(req, "fixed")
				}
				if scenario.status == http.StatusOK {
					return contents(req, "")
				}
				return errorResponse(req, scenario.status, "failed")
			})
			read := func() ([]byte, bool, error) {
				return loader.readFile(test.Context(), client, "org", "repo", "main", "file", &Config{})
			}
			_, exists, err := read()
			if exists != scenario.wantExists || (err != nil) != scenario.wantErr {
				test.Fatalf("first read: exists=%t, err=%v; want exists=%t, error=%t", exists, err, scenario.wantExists, scenario.wantErr)
			}
			content, exists, err := read()
			if err != nil || !exists || string(content) != scenario.wantNext {
				test.Fatalf("second read: got %q, exists=%t, err=%v; want %q", content, exists, err, scenario.wantNext)
			}
			if got := calls.Load(); got != scenario.wantRequests {
				test.Errorf("HTTP requests: got %d, want %d", got, scenario.wantRequests)
			}
		})
	}
}

func TestFileReadBounds(test *testing.T) {
	const (
		maxEntries = 512
		maxBytes   = 8 << 20
	)
	for _, scenario := range []struct {
		name          string
		size          int
		wantEntries   int
		wantBytes     int
		wantEvictions int64
	}{
		{"entry limit", 1, maxEntries, maxEntries, 1},
		{"exact byte limit", maxBytes, 1, maxBytes, maxEntries},
		{"oversized file", maxBytes + 1, maxEntries, maxEntries, 0},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			cache := testFileCache(test, "serve")
			add := func(path string, size int) {
				key := fileKey{path: path}
				file := &cachedFile{content: make([]byte, size), expires: time.Now().Add(time.Minute)}
				cache.pending[key] = file
				cache.finish(key, file)
			}
			for index := range maxEntries {
				add(strconv.Itoa(index), 1)
			}
			cache.entries.Get(fileKey{path: "0"})
			add("next", scenario.size)
			if got := cache.entries.Len(); got != scenario.wantEntries {
				test.Errorf("entries: got %d, want %d", got, scenario.wantEntries)
			}
			if cache.bytes != scenario.wantBytes || cache.resident.Value() != int64(scenario.wantBytes) {
				test.Errorf("bytes: got %d, gauge %d, want %d", cache.bytes, cache.resident.Value(), scenario.wantBytes)
			}
			if got := cache.evictions.Count(); got != scenario.wantEvictions {
				test.Errorf("evictions: got %d, want %d", got, scenario.wantEvictions)
			}
			if cache.entries.Contains(fileKey{path: "next"}) != (scenario.size <= maxBytes) {
				test.Errorf("unexpected admission for %d-byte file", scenario.size)
			}
			if scenario.wantEvictions > 0 && cache.entries.Contains(fileKey{path: "1"}) {
				test.Error("least recently used file was not evicted")
			}
		})
	}
}

func TestConfiguredFileReadBounds(test *testing.T) {
	type read struct {
		ref          string
		wantRequests int32
	}
	lru := []read{{"one", 1}, {"two", 2}, {"one", 2}, {"new", 3}, {"one", 3}, {"two", 4}}
	for _, scenario := range []struct {
		name          string
		maxEntries    int
		maxSize       datasize.ByteSize
		reads         []read
		wantEvictions int64
		wantBytes     int64
	}{
		{name: "entry count", maxEntries: 2, reads: lru, wantEvictions: 2, wantBytes: 6},
		{name: "content bytes", maxSize: 6, reads: lru, wantEvictions: 2, wantBytes: 6},
		{name: "both limits", maxEntries: 2, maxSize: 6, reads: lru, wantEvictions: 2, wantBytes: 6},
		{
			name:      "oversized file bypasses the cache",
			maxSize:   6,
			reads:     []read{{"one", 1}, {"two", 2}, {"oversized", 3}, {"oversized", 4}, {"one", 4}, {"two", 4}},
			wantBytes: 6,
		},
		{
			name:          "exact fit evicts both smaller files",
			maxSize:       6,
			reads:         []read{{"one", 1}, {"two", 2}, {"exact6", 3}, {"exact6", 3}},
			wantEvictions: 2,
			wantBytes:     6,
		},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			cfg := FileReadCacheConfig{
				Mode: "serve", TTL: time.Minute,
				MaxEntries: scenario.maxEntries, MaxSize: scenario.maxSize,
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
			for index, step := range scenario.reads {
				config, err := loader.LoadConfig(test.Context(), client, "org", "repo", step.ref)
				if err != nil || string(config.Content) != step.ref {
					test.Fatalf("read %d (%q): got %q, %v", index+1, step.ref, config.Content, err)
				}
				if got := calls.Load(); got != step.wantRequests {
					test.Fatalf("read %d (%q): got %d HTTP requests, want %d", index+1, step.ref, got, step.wantRequests)
				}
			}
			if got := cache.evictions.Count(); got != scenario.wantEvictions {
				test.Errorf("evictions: got %d, want %d", got, scenario.wantEvictions)
			}
			if got := cache.resident.Value(); got != scenario.wantBytes {
				test.Errorf("resident bytes: got %d, want %d", got, scenario.wantBytes)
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
	for _, scenario := range []struct {
		name        string
		elapsed     time.Duration
		status      int
		wantContent string
	}{
		{"at expiry", 5 * time.Second, http.StatusOK, "updated"},
		{"after expiry", 5*time.Second + time.Nanosecond, http.StatusOK, "updated"},
		{"not modified", 5 * time.Second, http.StatusNotModified, "original"},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "serve"))
				transport := httpcache.NewMemoryCacheTransport()
				var calls atomic.Int32
				transport.Transport = fileTransport(func(req *http.Request) (*http.Response, error) {
					if calls.Add(1) == 1 {
						response, err := contents(req, "original")
						response.Header.Set("ETag", `"v1"`)
						response.Header.Set("Cache-Control", "no-cache")
						return response, err
					}
					if req.Header.Get("If-None-Match") != `"v1"` {
						return nil, errors.New("expected conditional revalidation")
					}
					if scenario.status == http.StatusNotModified {
						return (&SavedResponse{Status: http.StatusNotModified}).Response(req), nil
					}
					return contents(req, "updated")
				})
				client := fileClient(test, transport.RoundTrip)
				read := func(want string, wantRequests int32) Config {
					test.Helper()
					config, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
					if err != nil || string(config.Content) != want || calls.Load() != wantRequests {
						test.Fatalf("got %q, %v, %d requests; want %q, %d requests", config.Content, err, calls.Load(), want, wantRequests)
					}
					return config
				}
				first := read("original", 1)
				beforeExpiry := 5*time.Second - time.Nanosecond
				time.Sleep(beforeExpiry)
				read("original", 1)
				time.Sleep(scenario.elapsed - beforeExpiry)
				read(scenario.wantContent, 2)
				first.Invalidate()
				time.Sleep(time.Second)
				read(scenario.wantContent, 2)
			})
		})
	}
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
