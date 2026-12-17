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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/gregjones/httpcache"
	"github.com/palantir/go-githubapp/githubapp"
)

var testSigningKey = sync.OnceValues(func() ([]byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), nil
})

type configOrigin func(*http.Request) SavedResponse

func (origin configOrigin) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && req.URL.Path == "/app/installations/1/access_tokens" {
		return (&SavedResponse{Status: 201, Body: `{"token":"test","expires_at":"2099-01-01T00:00:00Z"}`}).Response(req), nil
	}
	reply := origin(req)
	response := reply.Response(req)
	response.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	return response, nil
}

func ttlClient(test *testing.T, alwaysValidate bool, origin configOrigin) *github.Client {
	test.Helper()
	key, err := testSigningKey()
	if err != nil {
		test.Fatal(err)
	}
	creator := githubapp.NewClientCreator("https://api.example.test/", "", 1, key,
		githubapp.WithTransport(origin),
		githubapp.WithClientCaching(alwaysValidate, func() httpcache.Cache { return httpcache.NewMemoryCache() }))
	client, err := creator.NewInstallationClient(1)
	if err != nil {
		test.Fatal(err)
	}
	return client
}

func fileResponse(value, control string) SavedResponse {
	return SavedResponse{Status: http.StatusOK, Headers: map[string]string{"Cache-Control": control, "ETag": `"version"`},
		Body: fmt.Sprintf(`{"type":"file","encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(value)))}
}

func readConfig(test *testing.T, loader *Loader, client *github.Client, ref, want string) {
	test.Helper()
	config, err := loader.LoadConfig(test.Context(), client, "org", "repo", ref)
	if err != nil || string(config.Content) != want {
		test.Fatalf("read %q: got %q, %v; want %q", ref, config.Content, err, want)
	}
}

func TestInvalidateConfig(test *testing.T) {
	for _, scenario := range []struct {
		name    string
		hit     bool
		refresh bool
	}{
		{name: "first response"},
		{name: "cache hit", hit: true},
		{name: "delayed validation after refresh", hit: true, refresh: true},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			calls := 0
			client := ttlClient(test, true, func(req *http.Request) SavedResponse {
				calls++
				if calls == 1 {
					return fileResponse("bad: [", "max-age=60")
				}
				return fileResponse("fixed", "max-age=60")
			})
			loader := NewLoader([]string{"file"}, WithFileCacheTTL(time.Minute))
			config, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
			if err != nil {
				test.Fatal(err)
			}
			if scenario.hit {
				config, err = loader.LoadConfig(test.Context(), client, "org", "repo", "main")
				if err != nil {
					test.Fatal(err)
				}
			}
			if calls != 1 || string(config.Content) != "bad: [" {
				test.Fatalf("expected the first response, got %q after %d GETs", config.Content, calls)
			}
			if scenario.refresh {
				readConfig(test, loader.Fresh(), client, "main", "fixed")
			}
			config.Invalidate()
			readConfig(test, loader, client, "main", "fixed")
			config.Invalidate()
			readConfig(test, loader, client, "main", "fixed")
			if calls != 2 {
				test.Fatalf("got %d GETs, want one per version", calls)
			}
		})
	}
}

func TestInvalidateIdenticalRefresh(test *testing.T) {
	calls := 0
	client := ttlClient(test, true, func(req *http.Request) SavedResponse {
		calls++
		return fileResponse("unchanged", "max-age=60")
	})
	loader := NewLoader([]string{"file"}, WithFileCacheTTL(time.Minute))
	first, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
	if err != nil {
		test.Fatal(err)
	}
	readConfig(test, loader.Fresh(), client, "main", "unchanged")
	first.Invalidate()
	readConfig(test, loader, client, "main", "unchanged")
	if calls != 2 {
		test.Fatalf("invalidating an older generation evicted the refresh: %d GETs", calls)
	}
}

func TestInvalidateRemoteConfig(test *testing.T) {
	var local, remote int
	client := ttlClient(test, true, func(req *http.Request) SavedResponse {
		if req.URL.Path == "/repos/shared/settings/contents/config.yml" {
			remote++
			return fileResponse(fmt.Sprint(remote), "max-age=60")
		}
		local++
		return fileResponse("remote: shared/settings\npath: config.yml\nref: main", "max-age=60")
	})
	loader := NewLoader([]string{"file"}, WithFileCacheTTL(time.Minute))
	config, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
	if err != nil || !config.IsRemote || string(config.Content) != "1" {
		test.Fatalf("unexpected remote response: %+v, %v", config, err)
	}
	config.Invalidate()
	readConfig(test, loader, client, "main", "2")
	if local != 1 || remote != 2 {
		test.Fatalf("got %d pointer and %d remote GETs, want 1 and 2", local, remote)
	}
}

func TestInvalidateWithoutTTL(test *testing.T) {
	Config{}.Invalidate()
	calls := 0
	client := ttlClient(test, false, func(req *http.Request) SavedResponse {
		calls++
		return fileResponse("ok", "max-age=60")
	})
	loader := NewLoader([]string{"file"})
	config, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
	if err != nil {
		test.Fatal(err)
	}
	config.Invalidate()
	readConfig(test, loader, client, "main", "ok")
	if calls != 1 {
		test.Fatalf("unexpected change to ordinary HTTP caching: %d GETs", calls)
	}
}

func TestFileCacheTTL(test *testing.T) {
	for _, scenario := range []struct {
		name, control string
		ttl, elapsed  time.Duration
		wantRequests  int
	}{
		{"opt out", "private, max-age=60", 0, 0, 2},
		{"before expiry", "private, max-age=60", 5 * time.Second, 4 * time.Second, 1},
		{"at expiry", "private, max-age=60", 5 * time.Second, 5 * time.Second, 2},
		{"shorter server limit", "max-age=2", time.Minute, 2 * time.Second, 2},
		{"no cache", "no-cache, max-age=60", time.Minute, 0, 2},
		{"no store", "private, no-store, max-age=60", time.Minute, 0, 2},
		{"zero max age", "max-age=0", time.Minute, 0, 2},
		{"no max age", "private", time.Minute, 0, 2},
		{"conflicting max ages", "max-age=0, max-age=60", time.Minute, 0, 2},
		{"subsecond cap", "max-age=60", time.Millisecond, 0, 2},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				calls := 0
				client := ttlClient(test, true, func(req *http.Request) SavedResponse {
					calls++
					return fileResponse("ok", scenario.control)
				})
				loader := NewLoader([]string{"file"}, WithFileCacheTTL(scenario.ttl))
				readConfig(test, loader, client, "main", "ok")
				time.Sleep(scenario.elapsed)
				readConfig(test, loader, client, "main", "ok")
				if calls != scenario.wantRequests {
					test.Fatalf("got %d HTTP requests, want %d", calls, scenario.wantRequests)
				}
			})
		})
	}
}

func TestConfigRevalidation(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		calls := 0
		client := ttlClient(test, true, func(req *http.Request) SavedResponse {
			calls++
			if calls == 1 {
				return fileResponse("original", "max-age=60")
			}
			if req.Header.Get("If-None-Match") != `"version"` {
				test.Error("missing conditional request")
			}
			return SavedResponse{Status: http.StatusNotModified}
		})
		loader := NewLoader([]string{"file"}, WithFileCacheTTL(5*time.Second))
		for _, delay := range []time.Duration{0, 4 * time.Second, time.Second, time.Second} {
			time.Sleep(delay)
			readConfig(test, loader, client, "main", "original")
		}
		if calls != 2 {
			test.Fatalf("got %d requests, want unconditional GET and one revalidation", calls)
		}
	})
}

func TestSharedFileCachePolicy(test *testing.T) {
	for _, scenario := range []struct {
		name     string
		override *time.Duration
		fresh    bool
		want     string
		wantGETs int64
	}{
		{"same policy", nil, false, "cached", 1},
		{"bypass", new(time.Duration(0)), false, "updated", 2},
		{"shorter max age", new(time.Second), false, "updated", 2},
		{"fresh loader", nil, true, "updated", 2},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				var calls, attempts atomic.Int64
				transport := ttlClient(test, true, func(req *http.Request) SavedResponse {
					if calls.Add(1) == 1 {
						return fileResponse("cached", "max-age=60")
					}
					return fileResponse("updated", "max-age=60")
				}).Client().Transport
				release := make(chan struct{})
				client := fileClient(test, func(req *http.Request) (*http.Response, error) {
					resp, err := transport.RoundTrip(req)
					if attempts.Add(1) == 2 {
						// Hold the cache hit until the second caller has started.
						<-release
					}
					return resp, err
				})
				loader := NewLoader([]string{"file"}, WithSharedFileReads(), WithFileCacheTTL(30*time.Second))
				readConfig(test, loader, client, "main", "cached")
				time.Sleep(5 * time.Second)

				start := func(ctx context.Context, ld *Loader) <-chan string {
					result := make(chan string, 1)
					go func() {
						config, err := ld.LoadConfig(ctx, client, "org", "repo", "main")
						if err != nil {
							test.Error(err)
						}
						result <- string(config.Content)
					}()
					synctest.Wait()
					return result
				}
				first := start(test.Context(), loader)
				ctx := test.Context()
				if scenario.override != nil {
					ctx = githubapp.WithMaxCacheAge(ctx, *scenario.override)
				}
				if scenario.fresh {
					loader = loader.Fresh()
				}
				second := start(ctx, loader)
				close(release)
				if got := <-first; got != "cached" {
					test.Errorf("first read: got %q, want cached", got)
				}
				if got := <-second; got != scenario.want {
					test.Errorf("second read: got %q, want %q", got, scenario.want)
				}
				checkCount(test, "origin GETs including initial fill", calls.Load(), scenario.wantGETs)
				checkCount(test, "requests including cache hit", attempts.Load(), scenario.wantGETs+1)
			})
		})
	}
}

func TestFileCacheScope(test *testing.T) {
	calls := 0
	client := ttlClient(test, true, func(req *http.Request) SavedResponse {
		calls++
		return fileResponse(fmt.Sprint(calls), "max-age=60")
	})
	loader := NewLoader([]string{"file"}, WithFileCacheTTL(time.Minute))
	regular := NewLoader([]string{"file"})
	readConfig(test, loader, client, "main", "1")
	readConfig(test, loader, client, "other", "2")
	readConfig(test, regular, client, "main", "3")
	readConfig(test, regular, client, "main", "4")
	readConfig(test, loader, client, "main", "1")
	readConfig(test, loader.Fresh(), client, "main", "5")
	readConfig(test, loader, client, "main", "5")
	for range 2 {
		if _, _, err := client.PullRequests.Get(test.Context(), "org", "repo", 1); err != nil {
			test.Fatal(err)
		}
	}
	if calls != 7 {
		test.Fatalf("got %d requests, want 7", calls)
	}
}

func TestFileCacheDoesNotIncludeDefaultBranchLookup(test *testing.T) {
	var metadata, files int
	client := ttlClient(test, true, func(req *http.Request) SavedResponse {
		if req.URL.Path == "/repos/shared/settings" {
			metadata++
			return SavedResponse{Status: http.StatusOK, Headers: map[string]string{"Cache-Control": "max-age=60"}, Body: `{"default_branch":"main"}`}
		}
		files++
		return fileResponse("ok", "max-age=60")
	})
	loader := NewLoader([]string{"file"}, WithFileCacheTTL(time.Minute))
	for range 2 {
		config, err := loader.LoadRemoteRef(test.Context(), client, "org", RemoteRef{Remote: "shared/settings"})
		if err != nil || string(config.Content) != "ok" {
			test.Fatalf("got %q, %v", config.Content, err)
		}
	}
	if metadata != 2 || files != 1 {
		test.Fatalf("got %d metadata and %d file requests, want 2 and 1", metadata, files)
	}
}

func TestFileCacheSkipsFailures(test *testing.T) {
	for _, scenario := range []struct {
		name      string
		status    int
		body      string
		wantError bool
	}{
		{"not found", 404, `{}`, false},
		{"forbidden", 403, `{}`, true},
		{"server error", 500, `{}`, true},
		{"directory", 200, `[]`, false},
		{"invalid encoding", 200, `{"type":"file","encoding":"base64","content":"!"}`, true},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			calls := 0
			client := ttlClient(test, true, func(req *http.Request) SavedResponse {
				calls++
				if calls == 1 {
					return SavedResponse{Status: scenario.status, Headers: map[string]string{"Cache-Control": "max-age=60"}, Body: scenario.body}
				}
				return fileResponse("fixed", "max-age=60")
			})
			loader := NewLoader([]string{"file"}, WithOwnerDefault("", nil), WithFileCacheTTL(time.Minute))
			config, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
			if (err != nil) != scenario.wantError || err == nil && !config.IsUndefined() {
				test.Fatalf("unexpected config or error: %+v, %v", config, err)
			}
			readConfig(test, loader, client, "main", "fixed")
			readConfig(test, loader, client, "main", "fixed")
			if calls != 2 {
				test.Fatalf("got %d requests, want 2", calls)
			}
		})
	}
}

func TestFileCacheRemoteScope(test *testing.T) {
	var local, remote int
	origin := func(req *http.Request) SavedResponse {
		if req.URL.Path == "/repos/shared/settings/contents/config.yml" {
			remote++
			return fileResponse("shared", "max-age=60")
		}
		local++
		return fileResponse("remote: shared/settings\npath: config.yml\nref: stable", "max-age=60")
	}
	client := ttlClient(test, true, origin)
	loader := NewLoader([]string{"file"}, WithFileCacheTTL(time.Minute))
	for _, repo := range []string{"first", "second", "first"} {
		config, err := loader.LoadConfig(test.Context(), client, "org", repo, "main")
		if err != nil || !config.IsRemote || string(config.Content) != "shared" {
			test.Fatalf("unexpected config: %+v, %v", config, err)
		}
	}
	if local != 2 || remote != 1 {
		test.Fatalf("got %d local and %d remote GETs, want 2 and 1", local, remote)
	}
	ref := RemoteRef{Remote: "shared/settings", Path: "config.yml", Ref: "stable"}
	for _, reader := range []*github.Client{client, ttlClient(test, true, origin)} {
		if _, err := loader.LoadRemoteRef(test.Context(), reader, "org", ref); err != nil {
			test.Fatal(err)
		}
	}
	if remote != 2 {
		test.Fatalf("got %d remote GETs, want one per client", remote)
	}
}

func TestFreshConfigDoesNotAcceptLateFill(test *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	client := ttlClient(test, false, func(req *http.Request) SavedResponse {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return fileResponse("old", "max-age=60")
		}
		return fileResponse("new", "max-age=60")
	})
	loader := NewLoader([]string{"file"}, WithFileCacheTTL(time.Minute))
	result := make(chan error, 1)
	go func() {
		config, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
		if err == nil && string(config.Content) != "old" {
			err = fmt.Errorf("unexpected response %q", config.Content)
		}
		result <- err
	}()
	<-started
	readConfig(test, loader.Fresh(), client, "main", "new")
	close(release)
	if err := <-result; err != nil {
		test.Fatal(err)
	}
	readConfig(test, loader, client, "main", "new")
	if calls.Load() != 2 {
		test.Fatalf("got %d requests, want 2", calls.Load())
	}
}

func TestFreshConfigSkipsWarmHTTPResponse(test *testing.T) {
	calls := 0
	client := ttlClient(test, false, func(req *http.Request) SavedResponse {
		calls++
		return fileResponse(fmt.Sprint(calls), "max-age=60")
	})
	loader := NewLoader([]string{"file"}, WithFileCacheTTL(time.Minute))
	readConfig(test, loader, client, "main", "1")
	readConfig(test, loader, client, "main", "1")
	readConfig(test, loader.Fresh(), client, "main", "2")
	readConfig(test, loader, client, "main", "2")
}
