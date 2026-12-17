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

package githubapp

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gregjones/httpcache"
)

func TestCacheDoesNotStoreServerErrors(t *testing.T) {
	tests := map[string]struct {
		AlwaysValidate       bool
		CacheControl         string
		ExpectedCacheControl string
	}{
		"useFreshCachedResponses": {
			AlwaysValidate:       false,
			CacheControl:         "public, max-age=3600, must-revalidate",
			ExpectedCacheControl: "public, max-age=3600, must-revalidate, no-store",
		},
		"alwaysValidateCachedResponses": {
			AlwaysValidate:       true,
			CacheControl:         "public, max-age=3600, must-revalidate",
			ExpectedCacheControl: "public, max-age=0, must-revalidate, no-store",
		},
		"noStoreAlreadyPresent": {
			AlwaysValidate:       false,
			CacheControl:         "public, max-age=3600, must-revalidate, no-store",
			ExpectedCacheControl: "public, max-age=3600, must-revalidate, no-store",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			const requestURL = "https://api.github.com/resource"

			memoryCache := httpcache.NewMemoryCache()
			responseDate := time.Now().UTC().Format(http.TimeFormat)
			responses := []cacheTestResponse{
				{
					Status: http.StatusInternalServerError,
					Header: http.Header{
						"Cache-Control": {test.CacheControl},
						"Date":          {responseDate},
						"Etag":          {`"server-error"`},
					},
				},
				{
					Status: http.StatusOK,
					Header: http.Header{
						"Cache-Control": {"public, max-age=3600"},
						"Date":          {responseDate},
						"Etag":          {`"success"`},
					},
				},
			}
			if test.AlwaysValidate {
				responses = append(responses, cacheTestResponse{
					Status:              http.StatusNotModified,
					ExpectedIfNoneMatch: `"success"`,
				})
			}

			calls := 0
			mockTransport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				response := responses[calls]
				calls++
				if actual := req.Header.Get("If-None-Match"); actual != response.ExpectedIfNoneMatch {
					t.Errorf("incorrect validator on transport call %d: expected %q, actual %q",
						calls, response.ExpectedIfNoneMatch, actual)
				}
				return newCacheTestResponse(response.Status, response.Header), nil
			})

			client := &http.Client{Transport: mockTransport}
			applyMiddleware(client, [][]ClientMiddleware{{
				cache(func() httpcache.Cache { return memoryCache }, test.AlwaysValidate),
			}})

			firstResp := assertCacheTestRequest(t, client, requestURL, http.StatusInternalServerError)
			if actual := firstResp.Header.Get("Cache-Control"); actual != test.ExpectedCacheControl {
				t.Errorf("incorrect Cache-Control header: expected %q, actual %q", test.ExpectedCacheControl, actual)
			}

			assertCacheTestRequest(t, client, requestURL, http.StatusOK)
			if expected, actual := 2, calls; actual != expected {
				t.Fatalf("incorrect underlying call count after retry: expected %d, actual %d", expected, actual)
			}

			assertCacheTestRequest(t, client, requestURL, http.StatusOK)
			if expected, actual := len(responses), calls; actual != expected {
				t.Errorf("incorrect final underlying call count: expected %d, actual %d", expected, actual)
			}
		})
	}
}

func TestWithMaxCacheAge(test *testing.T) {
	for _, scenario := range []struct {
		name           string
		alwaysValidate bool
		ttl            time.Duration
		control        string
		status         int
		wantRequests   int
	}{
		{"override always validate", true, 30 * time.Second, "private, max-age=60", 200, 1},
		{"server expires first", true, 30 * time.Second, "max-age=5", 200, 2},
		{"caller expires first", false, 5 * time.Second, "max-age=60", 200, 2},
		{"force origin", false, 0, "max-age=60", 200, 2},
		{"no-cache", true, time.Minute, "no-cache, max-age=60", 200, 2},
		{"no-store", true, time.Minute, "no-store, max-age=60", 200, 2},
		{"missing", true, time.Minute, "max-age=60", 404, 2},
		{"failed", true, time.Minute, "max-age=60", 503, 2},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			synctest.Test(test, func(test *testing.T) {
				calls := 0
				client := cacheTestClient(scenario.alwaysValidate, func(req *http.Request) (*http.Response, error) {
					calls++
					if req.Header.Get("Cache-Control") != "" {
						test.Error("cache override sent to origin")
					}
					return newCacheTestResponse(scenario.status, http.Header{
						"Cache-Control": {scenario.control},
						"Date":          {time.Now().UTC().Format(http.TimeFormat)},
					}), nil
				})
				ctx := WithMaxCacheAge(test.Context(), scenario.ttl)
				for range 2 {
					cacheRequest(test, client, ctx, http.MethodGet, scenario.status)
					time.Sleep(5 * time.Second)
				}
				if calls != scenario.wantRequests {
					test.Fatalf("got %d requests, want %d", calls, scenario.wantRequests)
				}
			})
		})
	}
}

func TestMaxCacheAgeRespectsExplicitCacheControl(test *testing.T) {
	client := cacheTestClient(true, func(req *http.Request) (*http.Response, error) {
		test.Error("only-if-cached reached the origin")
		return newCacheTestResponse(http.StatusOK, nil), nil
	})
	ctx := WithMaxCacheAge(test.Context(), time.Minute)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example.test/repos/org/repo", nil)
	if err != nil {
		test.Fatal(err)
	}
	req.Header.Set("Cache-Control", "only-if-cached")
	resp, err := client.Do(req)
	if err != nil {
		test.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusGatewayTimeout {
		test.Fatalf("expected a cache-only miss, got %d", resp.StatusCode)
	}
}

func TestMaxCacheAgeIsRequestScoped(test *testing.T) {
	calls := 0
	client := cacheTestClient(true, func(req *http.Request) (*http.Response, error) {
		calls++
		return newCacheTestResponse(http.StatusOK, http.Header{
			"Cache-Control": {"max-age=60"},
			"Date":          {time.Now().UTC().Format(http.TimeFormat)},
		}), nil
	})
	normal := test.Context()
	short := WithMaxCacheAge(normal, 15*time.Second)
	long := WithMaxCacheAge(normal, time.Minute)
	for index, step := range []struct {
		ctx          context.Context
		method       string
		wantRequests int
	}{
		{long, http.MethodGet, 1},
		{long, http.MethodGet, 1},
		{normal, http.MethodGet, 2},
		{normal, http.MethodGet, 3},
		{short, http.MethodGet, 4},
		{short, http.MethodGet, 4},
		{long, http.MethodGet, 4},
		{long, http.MethodPost, 5},
		{long, http.MethodPost, 6},
		{WithMaxCacheAge(short, 2*time.Minute), http.MethodGet, 6},
		{WithMaxCacheAge(long, 15*time.Second), http.MethodGet, 6},
	} {
		cacheRequest(test, client, step.ctx, step.method, http.StatusOK)
		if calls != step.wantRequests {
			test.Fatalf("step %d: got %d requests, want %d", index+1, calls, step.wantRequests)
		}
	}
}

func cacheTestClient(alwaysValidate bool, origin roundTripperFunc) *http.Client {
	middleware := cache(func() httpcache.Cache { return httpcache.NewMemoryCache() }, alwaysValidate)
	return &http.Client{Transport: middleware(origin)}
}

func cacheRequest(test *testing.T, client *http.Client, ctx context.Context, method string, status int) {
	test.Helper()
	req, err := http.NewRequestWithContext(ctx, method, "https://api.example.test/repos/org/repo", nil)
	if err != nil {
		test.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		test.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		test.Fatal(err)
	}
	if resp.StatusCode != status {
		test.Fatalf("got status %d, want %d", resp.StatusCode, status)
	}
}

type cacheTestResponse struct {
	Status              int
	Header              http.Header
	ExpectedIfNoneMatch string
}

func newCacheTestResponse(status int, header http.Header) *http.Response {
	recorder := httptest.NewRecorder()
	maps.Copy(recorder.Header(), header)
	recorder.WriteHeader(status)
	return recorder.Result()
}

func assertCacheTestRequest(
	t *testing.T,
	client *http.Client,
	requestURL string,
	expectedStatus int,
) *http.Response {
	resp, err := client.Get(requestURL)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("failed to read response body: %v", err)
	}
	if actual := resp.StatusCode; actual != expectedStatus {
		t.Fatalf("incorrect response status: expected %d, actual %d", expectedStatus, actual)
	}
	return resp
}
