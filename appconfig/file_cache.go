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
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"
	"weak"

	"github.com/c2h5oh/datasize"
	"github.com/google/go-github/v93/github"
	"github.com/hashicorp/golang-lru/simplelru"
	"github.com/rcrowley/go-metrics"
	"golang.org/x/sync/singleflight"
)

const (
	defaultMaxFileEntries = 512
	defaultMaxFileBytes   = 8 << 20
)

type FileReadCacheConfig struct {
	Mode       string            `yaml:"mode"`
	TTL        time.Duration     `yaml:"ttl"`
	MaxEntries int               `yaml:"max_entries,omitempty"`
	MaxSize    datasize.ByteSize `yaml:"max_size,omitempty"`
}

func (cfg *FileReadCacheConfig) UnmarshalYAML(unmarshal func(any) error) error {
	var raw struct {
		Mode       string  `yaml:"mode"`
		TTL        string  `yaml:"ttl"`
		MaxEntries *string `yaml:"max_entries"`
		MaxSize    *string `yaml:"max_size"`
	}
	if err := unmarshal(&raw); err != nil {
		return err
	}
	*cfg = FileReadCacheConfig{Mode: raw.Mode}
	if raw.TTL != "" {
		ttl, err := time.ParseDuration(raw.TTL)
		if err != nil {
			return errors.New("cache.config_reads.ttl must be a duration such as 5s")
		}
		cfg.TTL = ttl
	}
	if raw.MaxEntries != nil {
		count, err := strconv.Atoi(*raw.MaxEntries)
		if err != nil || count <= 0 {
			return errors.New("cache.config_reads.max_entries must be a positive integer")
		}
		cfg.MaxEntries = count
	}
	if raw.MaxSize != nil {
		if err := cfg.MaxSize.UnmarshalText([]byte(*raw.MaxSize)); err != nil || cfg.MaxSize == 0 {
			return errors.New("cache.config_reads.max_size must be a positive byte size such as 8MB")
		}
	}
	return nil
}

func (cfg FileReadCacheConfig) Validate(maxTTL time.Duration) error {
	switch cfg.Mode {
	case "", "off", "coalesce":
	case "serve":
		if cfg.TTL <= 0 {
			return errors.New("cache.config_reads.ttl must be positive in serve mode")
		}
	default:
		return errors.New("cache.config_reads.mode must be off, coalesce or serve")
	}
	if cfg.TTL < 0 || cfg.TTL > maxTTL {
		return fmt.Errorf("cache.config_reads.ttl must be between zero and %s", maxTTL)
	}
	if cfg.MaxEntries < 0 {
		return errors.New("cache.config_reads.max_entries must not be negative")
	}
	if cfg.MaxSize > math.MaxInt {
		return errors.New("cache.config_reads.max_size exceeds the supported byte count")
	}
	return nil
}

type fileKey struct {
	client weak.Pointer[github.Client]
	origin string
	owner  string
	repo   string
	ref    string
	path   string
}

type cachedFile struct {
	content []byte
	expires time.Time
}

type fileRef struct {
	cache *FileReadCache
	key   fileKey
	value weak.Pointer[cachedFile]
}

func (config Config) Invalidate() {
	for _, ref := range config.files {
		cache := ref.cache
		cache.mu.Lock()
		if current, ok := cache.entries.Peek(ref.key); ok && current == ref.value.Value() {
			cache.entries.Remove(ref.key)
		}
		cache.mu.Unlock()
	}
}

type fileResult struct {
	file       *cachedFile
	exists     bool
	panicValue any
}

type FileReadCache struct {
	ttl      time.Duration
	shutdown context.Context
	cancel   context.CancelFunc

	mu       sync.Mutex
	group    singleflight.Group
	pending  map[fileKey]*cachedFile
	entries  *simplelru.LRU
	bytes    int
	maxBytes int

	fetches   metrics.Counter
	joins     metrics.Counter
	hits      metrics.Counter
	bypasses  metrics.Counter
	evictions metrics.Counter
	resident  metrics.Gauge
}

func NewFileReadCache(cfg FileReadCacheConfig, maxTTL time.Duration, registry metrics.Registry) (*FileReadCache, error) {
	if err := cfg.Validate(maxTTL); err != nil {
		return nil, err
	}
	if cfg.Mode == "" || cfg.Mode == "off" {
		return nil, nil
	}
	counter := func(name string) metrics.Counter {
		return metrics.GetOrRegisterCounter("config_reads."+name+".total", registry)
	}
	cache := &FileReadCache{
		pending:   make(map[fileKey]*cachedFile),
		fetches:   counter("fetches"),
		joins:     counter("joins"),
		hits:      counter("hits"),
		bypasses:  counter("bypasses"),
		evictions: counter("evictions"),
		resident:  metrics.GetOrRegisterGauge("config_reads.bytes", registry),
	}
	if cfg.Mode == "serve" {
		cache.ttl = cfg.TTL
		cache.maxBytes = cmp.Or(int(cfg.MaxSize), defaultMaxFileBytes)
		entries, err := simplelru.NewLRU(cmp.Or(cfg.MaxEntries, defaultMaxFileEntries), func(_, value any) {
			cache.bytes -= len(value.(*cachedFile).content)
			cache.resident.Update(int64(cache.bytes))
		})
		if err != nil {
			return nil, err
		}
		cache.entries = entries
	}
	cache.shutdown, cache.cancel = context.WithCancel(context.Background())
	return cache, nil
}

func (cache *FileReadCache) Close() {
	if cache != nil {
		cache.cancel()
	}
}

func NewInstallationLoader(paths []string, cache *FileReadCache, opts ...Option) *Loader {
	loader := NewLoader(paths, opts...)
	loader.fileReads = cache
	return loader
}

func (loader Loader) Fresh() *Loader {
	loader.fresh = true
	return &loader
}

func (loader *Loader) ServesCachedFiles() bool {
	return !loader.fresh && loader.fileReads != nil && loader.fileReads.ttl > 0
}

func (loader *Loader) readFile(ctx context.Context, client *github.Client, owner, repo, ref, path string, config *Config) ([]byte, bool, error) {
	cache := loader.fileReads
	if cache == nil {
		return getFileContents(ctx, client, owner, repo, ref, path)
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := cache.shutdown.Err(); err != nil {
		return nil, false, err
	}

	key := fileKey{weak.Make(client), client.BaseURL(), owner, repo, ref, path}
	if loader.fresh {
		cache.forget(key)
		cache.bypasses.Inc(1)
		return getFileContents(ctx, client, owner, repo, ref, path)
	}

	cache.mu.Lock()
	if cache.entries != nil {
		if value, ok := cache.entries.Get(key); ok {
			file := value.(*cachedFile)
			if time.Now().Before(file.expires) {
				cache.mu.Unlock()
				cache.hits.Inc(1)
				return config.copyFile(cache, key, file), true, nil
			}
			cache.entries.Remove(key)
		}
	}
	file := cache.pending[key]
	if file == nil {
		file = &cachedFile{}
		cache.pending[key] = file
	} else {
		cache.joins.Inc(1)
	}
	result := cache.group.DoChan(fmt.Sprintf("%p", file), func() (any, error) {
		return cache.fetch(ctx, client, key, file)
	})
	cache.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-cache.shutdown.Done():
		return nil, false, cache.shutdown.Err()
	case response := <-result:
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		read := response.Val.(fileResult)
		if read.panicValue != nil {
			panic(read.panicValue)
		}
		return config.copyFile(cache, key, read.file), read.exists, response.Err
	}
}

func (cache *FileReadCache) fetch(ctx context.Context, client *github.Client, key fileKey, file *cachedFile) (value any, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			value = fileResult{panicValue: failure}
		}
		cache.finish(key, file)
	}()

	cache.fetches.Inc(1)
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	stop := context.AfterFunc(cache.shutdown, cancel)
	defer stop()

	content, exists, err := getFileContents(readCtx, client, key.owner, key.repo, key.ref, key.path)
	file.content = content
	if exists && err == nil && cache.ttl > 0 {
		file.expires = time.Now().Add(cache.ttl)
	}
	return fileResult{file: file, exists: exists}, err
}

func (config *Config) copyFile(cache *FileReadCache, key fileKey, file *cachedFile) []byte {
	if !file.expires.IsZero() {
		config.files = append(config.files, fileRef{cache, key, weak.Make(file)})
	}
	return bytes.Clone(file.content)
}

func (cache *FileReadCache) forget(key fileKey) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	delete(cache.pending, key)
	if cache.entries != nil {
		cache.entries.Remove(key)
	}
}

func (cache *FileReadCache) finish(key fileKey, file *cachedFile) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.pending[key] != file {
		return
	}
	delete(cache.pending, key)
	if file.expires.IsZero() || len(file.content) > cache.maxBytes {
		file.expires = time.Time{}
		return
	}
	for cache.bytes > cache.maxBytes-len(file.content) {
		cache.entries.RemoveOldest()
		cache.evictions.Inc(1)
	}
	cache.bytes += len(file.content)
	if cache.entries.Add(key, file) {
		cache.evictions.Inc(1)
	}
	cache.resident.Update(int64(cache.bytes))
}
