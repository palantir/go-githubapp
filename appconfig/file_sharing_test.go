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
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-github/v93/github"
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

func checkCount(test *testing.T, name string, got, want int64) {
	test.Helper()
	if got != want {
		test.Errorf("%s: got %d, want %d", name, got, want)
	}
}

func checkFile(test *testing.T, loader *Loader, client *github.Client, ref, want string) {
	test.Helper()
	config, err := loader.LoadConfig(test.Context(), client, "org", "repo", ref)
	if err != nil || string(config.Content) != want {
		test.Fatalf("read %q: got %q, %v; want %q", ref, config.Content, err, want)
	}
}

func TestShareOverlappingReads(test *testing.T) {
	for _, scenario := range []struct {
		name         string
		options      []Option
		status       int
		wantRequests int64
	}{
		{"disabled", nil, http.StatusOK, 20},
		{"success", []Option{WithSharedFileReads()}, http.StatusOK, 1},
		{"not found", []Option{WithSharedFileReads()}, http.StatusNotFound, 1},
		{"server error", []Option{WithSharedFileReads()}, http.StatusInternalServerError, 1},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				loader := NewLoader([]string{"file"}, append(scenario.options, WithOwnerDefault("", nil))...)
				var calls atomic.Int64
				release := make(chan struct{})
				client := fileClient(test, func(req *http.Request) (*http.Response, error) {
					count := calls.Add(1)
					<-release
					if count > scenario.wantRequests {
						return contents(req, "next")
					}
					if scenario.status != http.StatusOK {
						return errorResponse(req, scenario.status, "failed")
					}
					return contents(req, "original")
				})
				type result struct {
					config Config
					err    error
				}
				results := make(chan result, 20)
				for range 20 {
					go func() {
						config, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
						results <- result{config, err}
					}()
				}
				synctest.Wait()
				close(release)
				for range 20 {
					read := <-results
					switch scenario.status {
					case http.StatusOK:
						if read.err != nil || string(read.config.Content) != "original" {
							test.Fatalf("read: got %q, %v", read.config.Content, read.err)
						}
						read.config.Content[0] = 'x'
					case http.StatusNotFound:
						if read.err != nil || !read.config.IsUndefined() {
							test.Fatalf("expected missing config, got %+v, %v", read.config, read.err)
						}
					default:
						if read.err == nil {
							test.Fatal("expected server error")
						}
					}
				}
				checkCount(test, "overlapping requests", calls.Load(), scenario.wantRequests)
				checkFile(test, loader, client, "main", "next")
				checkCount(test, "including later read", calls.Load(), scenario.wantRequests+1)
			})
		})
	}
}

func TestSharedReadKey(test *testing.T) {
	for _, scenario := range []struct {
		name, owner, repo, ref, path string
		newClient, copyLoader        bool
		wantRequests                 int64
	}{
		{"same key", "org", "repo", "main", "file", false, false, 1},
		{"loader copy", "org", "repo", "main", "file", false, true, 2},
		{"client", "org", "repo", "main", "file", true, false, 2},
		{"owner", "other", "repo", "main", "file", false, false, 2},
		{"repository", "org", "other", "main", "file", false, false, 2},
		{"full ref", "org", "repo", "refs/heads/main", "file", false, false, 2},
		{"ref case", "org", "repo", "MAIN", "file", false, false, 2},
		{"empty ref", "org", "repo", "", "file", false, false, 2},
		{"path case", "org", "repo", "main", "FILE", false, false, 2},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				loader := NewLoader([]string{scenario.path}, WithSharedFileReads())
				var calls atomic.Int64
				release := make(chan struct{})
				transport := func(req *http.Request) (*http.Response, error) {
					calls.Add(1)
					<-release
					return contents(req, "ok")
				}
				client := fileClient(test, transport)
				other := client
				if scenario.newClient {
					other = fileClient(test, transport)
				}
				otherLoader := loader
				if scenario.copyLoader {
					otherLoader = new(*loader)
				}
				go func() {
					_, err := loader.LoadConfig(test.Context(), client, scenario.owner, scenario.repo, scenario.ref)
					if err != nil {
						test.Error(err)
					}
				}()
				synctest.Wait()
				go func() {
					remote := RemoteRef{Remote: "org/repo", Path: "file", Ref: "main"}
					_, err := otherLoader.LoadRemoteRef(test.Context(), other, "org", remote)
					if err != nil {
						test.Error(err)
					}
				}()
				synctest.Wait()
				checkCount(test, "concurrent requests", calls.Load(), scenario.wantRequests)
				close(release)
				synctest.Wait()
				checkCount(test, "total requests", calls.Load(), scenario.wantRequests)
			})
		})
	}
}

func TestFileReadCancellation(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		loader := NewLoader([]string{"file"}, WithSharedFileReads())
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

		canceled, cancel := context.WithCancel(test.Context())
		cancel()
		if err := <-start(canceled); !errors.Is(err, context.Canceled) {
			test.Errorf("already canceled: got %v, want context canceled", err)
		}
		synctest.Wait()
		checkCount(test, "HTTP requests before starting a live read", calls.Load(), 0)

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

func TestSharedReadTimeout(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		loader := NewLoader([]string{"file"}, WithSharedFileReads())
		client := fileClient(test, func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		start := time.Now()
		_, err := loader.LoadConfig(test.Context(), client, "org", "repo", "main")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Minute {
			test.Fatalf("got %v, want deadline exceeded", err)
		}
	})
}

func TestSharedReadPanicReachesCallersAndAllowsRetry(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		loader := NewLoader([]string{"file"}, WithSharedFileReads())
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
