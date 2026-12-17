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

package cachepolicy

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/gregjones/httpcache"
)

type maxAgeKey struct{}
type refreshKey struct{}
type entryKey struct{}

// MaxAge distinguishes an explicit cache bypass from an absent override.
func MaxAge(ctx context.Context) (time.Duration, bool) {
	age, ok := ctx.Value(maxAgeKey{}).(time.Duration)
	return age, ok
}

func WithMaxAge(ctx context.Context, age time.Duration) context.Context {
	if current, ok := MaxAge(ctx); ok && current <= age {
		return ctx
	}
	return context.WithValue(ctx, maxAgeKey{}, age)
}

func WithRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, refreshKey{}, true)
}

type transport struct {
	standard   *httpcache.Transport
	origin     http.RoundTripper
	mu         sync.Mutex
	active     map[string]*requestCache
	generation uint64
}

func NewTransport(standard *httpcache.Transport, origin http.RoundTripper) http.RoundTripper {
	return &transport{standard: standard, origin: origin, active: make(map[string]*requestCache)}
}

const versionSize = 8

type Entry struct {
	transport weak.Pointer[transport]
	key       string
	version   uint64
}

func FromResponse(resp *http.Response) *Entry {
	if resp == nil || resp.Request == nil {
		return nil
	}
	entry, _ := resp.Request.Context().Value(entryKey{}).(*Entry)
	return entry
}

func (entry *Entry) Invalidate() {
	if entry == nil || entry.version == 0 {
		return
	}
	tr := entry.transport.Value()
	if tr == nil {
		return
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	data, ok := tr.standard.Cache.Get(entry.key)
	if ok && len(data) >= versionSize && binary.BigEndian.Uint64(data) == entry.version {
		tr.standard.Cache.Delete(entry.key)
	}
}

type requestCache struct {
	owner   *transport
	entry   *Entry
	maxAge  time.Duration
	refresh bool
}

func (tr *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	age, override := MaxAge(req.Context())
	if !override || req.Method != http.MethodGet || req.Header.Get("Range") != "" || req.Header.Get("Cache-Control") != "" {
		return tr.standard.RoundTrip(req)
	}
	if age < time.Second {
		return tr.origin.RoundTrip(req)
	}

	refresh, _ := req.Context().Value(refreshKey{}).(bool)
	key := "max-age:" + strconv.FormatInt(int64(age/time.Second), 10) + ":" + req.URL.String()
	entry := &Entry{transport: weak.Make(tr), key: key}
	view := &requestCache{owner: tr, entry: entry, maxAge: age, refresh: refresh}
	scoped := *tr.standard
	scoped.Cache = view
	scoped.Transport = view
	var handedOff bool
	defer func() {
		if !handedOff {
			view.release()
		}
	}()
	resp, err := scoped.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		view.Delete(key)
		return resp, nil
	}
	if resp.Request == nil {
		resp.Request = req
	}
	resp.Request = resp.Request.WithContext(context.WithValue(resp.Request.Context(), entryKey{}, entry))
	if entry.version == 0 {
		resp.Body = &responseBody{ReadCloser: resp.Body, view: view}
	}
	handedOff = true
	return resp, nil
}

type responseBody struct {
	io.ReadCloser
	view *requestCache
}

func (body *responseBody) Close() error {
	body.view.release()
	return body.ReadCloser.Close()
}

func (view *requestCache) RoundTrip(req *http.Request) (*http.Response, error) {
	tr := view.owner
	view.entry.version = 0
	tr.mu.Lock()
	tr.active[view.entry.key] = view
	if view.refresh {
		tr.standard.Cache.Delete(view.entry.key)
	}
	tr.mu.Unlock()

	resp, err := tr.origin.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotModified {
		capFreshness(resp, view.maxAge)
	}
	return resp, nil
}

func capFreshness(response *http.Response, ttl time.Duration) {
	if response.Header == nil {
		response.Header = make(http.Header)
	}
	control := strings.Join(response.Header.Values("Cache-Control"), ",")
	if control == "" && response.StatusCode == http.StatusNotModified {
		return
	}
	var seconds int64
	seenMaxAge := false
	var directives []string
	for directive := range strings.SplitSeq(control, ",") {
		directive = strings.TrimSpace(directive)
		name, value, _ := strings.Cut(directive, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		switch name {
		case "max-age":
			age, err := strconv.ParseUint(strings.TrimSpace(value), 10, 63)
			if err == nil && !seenMaxAge {
				seconds = min(int64(age), int64(ttl/time.Second))
			} else {
				seconds = 0
			}
			seenMaxAge = true
		case "no-store", "no-cache":
			directives = append(directives, name)
		case "stale-if-error", "":
		default:
			directives = append(directives, directive)
		}
	}
	directives = append(directives, "max-age="+strconv.FormatInt(seconds, 10))
	response.Header.Set("Cache-Control", strings.Join(directives, ", "))
}

func (view *requestCache) Get(_ string) ([]byte, bool) {
	if view.refresh {
		return nil, false
	}
	data, ok := view.owner.standard.Cache.Get(view.entry.key)
	if !ok || len(data) < versionSize {
		return nil, false
	}
	view.entry.version = binary.BigEndian.Uint64(data)
	return data[versionSize:], true
}

func (view *requestCache) Set(_ string, response []byte) {
	tr := view.owner
	key := view.entry.key
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.active[key] != view {
		return
	}
	delete(tr.active, key)
	tr.generation++
	view.entry.version = tr.generation
	data := make([]byte, versionSize+len(response))
	binary.BigEndian.PutUint64(data, tr.generation)
	copy(data[versionSize:], response)
	tr.standard.Cache.Set(key, data)
}

func (view *requestCache) Delete(_ string) {
	view.finish(true)
}

func (view *requestCache) release() {
	view.finish(false)
}

func (view *requestCache) finish(remove bool) {
	tr := view.owner
	key := view.entry.key
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.active[key] == view {
		delete(tr.active, key)
		if remove {
			tr.standard.Cache.Delete(key)
		}
	}
}
