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

package configcache

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gregjones/httpcache"
)

type policyKey struct{}
type readKey struct{}

type Policy struct {
	TTL   time.Duration
	Fresh bool
}

func (policy Policy) WithContext(ctx context.Context) context.Context {
	if policy.TTL <= 0 && !policy.Fresh {
		return ctx
	}
	return context.WithValue(ctx, policyKey{}, policy)
}

type transport struct {
	standard *httpcache.Transport
	origin   http.RoundTripper
	mu       sync.Mutex
	active   map[string]*Read
}

func NewTransport(standard *httpcache.Transport, origin http.RoundTripper) http.RoundTripper {
	return &transport{standard: standard, origin: origin, active: make(map[string]*Read)}
}

type Read struct {
	policy    Policy
	transport *transport
	key       string
	response  []byte
	discard   bool
}

func Begin(ctx context.Context) (context.Context, *Read) {
	policy, ok := ctx.Value(policyKey{}).(Policy)
	if !ok {
		return ctx, nil
	}
	read := &Read{policy: policy}
	return context.WithValue(ctx, readKey{}, read), read
}

func (tr *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	read, _ := req.Context().Value(readKey{}).(*Read)
	if read == nil || req.Method != http.MethodGet || read.transport != nil {
		return tr.standard.RoundTrip(req)
	}

	read.transport = tr
	read.key = "appconfig:" + strconv.FormatInt(int64(read.policy.TTL), 10) + ":" + req.URL.String()
	tr.mu.Lock()
	tr.active[read.key] = read
	if read.policy.Fresh {
		tr.standard.Cache.Delete(read.key)
	}
	tr.mu.Unlock()

	scoped := *tr.standard
	scoped.Cache = read
	scoped.Transport = read
	return scoped.RoundTrip(req)
}

func (read *Read) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := read.transport.origin.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNotModified {
		read.discard = true
		return response, nil
	}
	capFreshness(response, read.policy.TTL)
	return response, nil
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

func (read *Read) Get(_ string) ([]byte, bool) {
	if read.policy.Fresh {
		return nil, false
	}
	return read.transport.standard.Cache.Get(read.key)
}

func (read *Read) Set(_ string, data []byte) {
	read.response = data
}

func (read *Read) Delete(_ string) {
	read.discard = true
}

func (read *Read) Finish(success bool) {
	if read == nil || read.transport == nil {
		return
	}
	tr := read.transport
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.active[read.key] != read {
		return
	}
	delete(tr.active, read.key)
	if !success || read.discard {
		tr.standard.Cache.Delete(read.key)
	} else if read.response != nil {
		tr.standard.Cache.Set(read.key, read.response)
	}
}
