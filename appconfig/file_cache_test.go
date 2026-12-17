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
	"reflect"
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
	"go.yaml.in/yaml/v4"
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
	return newTestCache(test, FileReadCacheConfig{Mode: mode, TTL: 5 * time.Second})
}

func newTestCache(test *testing.T, cfg FileReadCacheConfig) *FileReadCache {
	test.Helper()
	cache, err := NewFileReadCache(cfg, time.Minute, metrics.NewRegistry())
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(cache.Close)
	return cache
}

func checkCount(test *testing.T, name string, got, want int64) {
	test.Helper()
	if got != want {
		test.Errorf("%s: got %d, want %d", name, got, want)
	}
}

func checkFile(test *testing.T, loader *Loader, client *github.Client, ref, want string) Config {
	test.Helper()
	config, err := loader.LoadConfig(test.Context(), client, "org", "repo", ref)
	if err != nil || string(config.Content) != want {
		test.Fatalf("read %q: got %q, %v; want %q", ref, config.Content, err, want)
	}
	return config
}

func TestFileReadCacheConfig(test *testing.T) {
	var config FileReadCacheConfig
	input := []byte("mode: serve\nttl: 5s\nmax_entries: 16\nmax_size: 2MB")
	if err := yaml.Load(input, &config, yaml.WithV2Defaults(), yaml.WithKnownFields()); err != nil {
		test.Fatal(err)
	}
	want := FileReadCacheConfig{Mode: "serve", TTL: 5 * time.Second, MaxEntries: new(16), MaxSize: new(2 * datasize.MB)}
	if !reflect.DeepEqual(config, want) {
		test.Fatalf("got %+v, want %+v", config, want)
	}
	if err := config.Validate(time.Minute); err != nil {
		test.Fatal(err)
	}
	for _, invalid := range []string{
		"mode: bad", "mode: serve", "ttl: 15", "ttl: 61s", "ttl: -1s",
		"max_entries: -1", "max_entries: 0", "max_entries: 1.5",
		"max_size: 0B", "max_size: invalid", "max_size: 8EB", "unknown: true",
	} {
		test.Run(invalid, func(test *testing.T) {
			var config FileReadCacheConfig
			err := yaml.Load([]byte(invalid), &config, yaml.WithV2Defaults(), yaml.WithKnownFields())
			if err == nil && config.Validate(time.Minute) == nil {
				test.Fatalf("accepted invalid configuration %q", invalid)
			}
		})
	}
}

func TestFileReadModes(test *testing.T) {
	for _, scenario := range []struct {
		mode         string
		wantRequests int64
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
				var calls atomic.Int64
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

				checkCount(test, "HTTP requests", calls.Load(), scenario.wantRequests)
				if cache != nil {
					checkCount(test, "fetches", cache.fetches.Count(), scenario.wantRequests)
					checkCount(test, "joins", cache.joins.Count(), scenario.wantJoins)
					checkCount(test, "hits", cache.hits.Count(), scenario.wantHits)
				}
			})
		})
	}
}

func TestFileReadCancellation(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "coalesce"))
		var calls atomic.Int64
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
		checkCount(test, "HTTP requests", calls.Load(), 1)
	})
}

func TestFileReadKeyIsolation(test *testing.T) {
	for _, scenario := range []struct {
		name                   string
		owner, repo, ref, path string
		newClient              bool
		wantRequests           int64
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
			var calls atomic.Int64
			transport := func(req *http.Request) (*http.Response, error) {
				return contents(req, fmt.Sprint(calls.Add(1)))
			}
			client := fileClient(test, transport)
			original := NewInstallationLoader([]string{"file"}, cache)
			first := checkFile(test, original, client, "main", "1")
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
			var calls atomic.Int64
			client := fileClient(test, func(req *http.Request) (*http.Response, error) {
				return contents(req, fmt.Sprint(calls.Add(1)))
			})
			checkFile(test, loader, client, "main", "1")
			checkFile(test, scenario.reader(loader), client, "main", "2")
			checkFile(test, loader, client, "main", scenario.wantAfter)
		})
	}
}

func TestFreshReadFencesEarlierFlight(test *testing.T) {
	cache := testFileCache(test, "serve")
	loader := NewInstallationLoader([]string{"file"}, cache)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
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
		wantRequests int64
	}{
		{name: "empty file", status: http.StatusOK, wantExists: true, wantRequests: 1},
		{name: "missing file", status: http.StatusNotFound, wantNext: "fixed", wantRequests: 2},
		{name: "permission denied", status: http.StatusForbidden, wantErr: true, wantNext: "fixed", wantRequests: 2},
		{name: "server error", status: http.StatusInternalServerError, wantErr: true, wantNext: "fixed", wantRequests: 2},
		{name: "bare 304", status: http.StatusNotModified, wantErr: true, wantNext: "fixed", wantRequests: 2},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "serve"))
			var calls atomic.Int64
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
			checkCount(test, "HTTP requests", calls.Load(), scenario.wantRequests)
		})
	}
}

func TestFileReadDefaults(test *testing.T) {
	cache := testFileCache(test, "serve")
	checkCount(test, "default byte limit", int64(cache.maxBytes), 8<<20)
	loader := NewInstallationLoader([]string{"file"}, cache, WithRemoteRefParser(nil))
	client := fileClient(test, func(req *http.Request) (*http.Response, error) {
		return contents(req, "x")
	})
	for index := range 512 {
		checkFile(test, loader, client, strconv.Itoa(index), "x")
	}
	checkCount(test, "evictions at capacity", cache.evictions.Count(), 0)
	checkFile(test, loader, client, "next", "x")
	checkCount(test, "evictions after overflow", cache.evictions.Count(), 1)
	checkCount(test, "entries", int64(cache.entries.Len()), 512)
	checkCount(test, "resident bytes", cache.resident.Value(), 512)
}

func TestConfiguredFileReadBounds(test *testing.T) {
	type read struct {
		ref          string
		wantRequests int64
	}
	lru := []read{{"one", 1}, {"two", 2}, {"one", 2}, {"new", 3}, {"one", 3}, {"two", 4}}
	for _, scenario := range []struct {
		name          string
		maxEntries    *int
		maxSize       *datasize.ByteSize
		reads         []read
		wantEvictions int64
		wantBytes     int64
	}{
		{name: "entry count", maxEntries: new(2), reads: lru, wantEvictions: 2, wantBytes: 6},
		{name: "content bytes", maxSize: new(6 * datasize.B), reads: lru, wantEvictions: 2, wantBytes: 6},
		{name: "both limits", maxEntries: new(2), maxSize: new(6 * datasize.B), reads: lru, wantEvictions: 2, wantBytes: 6},
		{
			name:      "oversized file bypasses the cache",
			maxSize:   new(6 * datasize.B),
			reads:     []read{{"one", 1}, {"two", 2}, {"oversized", 3}, {"oversized", 4}, {"one", 4}, {"two", 4}},
			wantBytes: 6,
		},
		{
			name:          "exact fit evicts both smaller files",
			maxSize:       new(6 * datasize.B),
			reads:         []read{{"one", 1}, {"two", 2}, {"exact6", 3}, {"exact6", 3}},
			wantEvictions: 2,
			wantBytes:     6,
		},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			cache := newTestCache(test, FileReadCacheConfig{
				Mode: "serve", TTL: time.Minute,
				MaxEntries: scenario.maxEntries, MaxSize: scenario.maxSize,
			})
			loader := NewInstallationLoader([]string{"file"}, cache, WithRemoteRefParser(nil))
			var calls atomic.Int64
			client := fileClient(test, func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return contents(req, req.URL.Query().Get("ref"))
			})
			for index, step := range scenario.reads {
				checkFile(test, loader, client, step.ref, step.ref)
				checkCount(test, fmt.Sprintf("read %d (%q) HTTP requests", index+1, step.ref), calls.Load(), step.wantRequests)
			}
			checkCount(test, "evictions", cache.evictions.Count(), scenario.wantEvictions)
			checkCount(test, "resident bytes", cache.resident.Value(), scenario.wantBytes)
		})
	}
}

func TestSharedReadPanicReachesCallersAndAllowsRetry(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		loader := NewInstallationLoader([]string{"file"}, testFileCache(test, "serve"))
		release := make(chan struct{})
		failure := errors.New("read failed")
		var calls atomic.Int64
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
		checkFile(test, loader, client, "main", "ok")
		checkCount(test, "HTTP requests after retry", calls.Load(), 2)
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
		checkFile(test, loader, client, "main", want)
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
				var calls atomic.Int64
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
				read := func(want string, wantRequests int64) Config {
					test.Helper()
					config := checkFile(test, loader, client, "main", want)
					checkCount(test, "HTTP requests", calls.Load(), wantRequests)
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
	var calls atomic.Int64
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
