package helpers

import (
	"container/list"
	"sync"
	"time"
)

// cacheEntryOverheadBytes approximates the per-entry bookkeeping cost (map
// entry, slice header, list element) added to the stored key and data when
// accounting the in-memory cache's byte budget.
const cacheEntryOverheadBytes = 64

type memoryCacheEntry struct {
	data      []byte
	size      int64
	expiresAt time.Time
	hasTTL    bool
}

// InMemoryCacheStore implements the CacheStore interface with an in-memory map,
// least-recently-used eviction, and a byte budget.
//
// The byte budget is resolved from CacheConfig.MaxBytes: a positive value is an
// explicit limit, zero uses DefaultCacheBudgetPercent of the detected memory
// limit (or DefaultCacheFallbackBytes), and a negative value disables the byte
// bound. The entry-count bound is optional: a positive MaxEntries sets an
// explicit cap, while zero or a negative value applies no entry-count cap;
// both bounds are enforced together. When neither bound is active the
// store keeps no LRU bookkeeping: a read takes only the shared lock and records
// no recency, avoiding an exclusive lock on every Get plus a list element and
// an index entry per key for a list nothing ever evicts from.
type InMemoryCacheStore struct {
	mu         sync.RWMutex
	entries    map[string]memoryCacheEntry
	lru        *list.List
	lruIndex   map[string]*list.Element
	maxEntries int
	maxBytes   int64
	totalBytes int64
	config     *CacheConfig
}

func NewInMemoryCacheStore(config *CacheConfig) *InMemoryCacheStore {
	s := &InMemoryCacheStore{
		entries:    make(map[string]memoryCacheEntry),
		maxEntries: resolveCacheMaxEntries(config),
		maxBytes:   resolveMemoryMaxBytes(config),
		config:     config,
	}
	if s.bounded() {
		s.lru = list.New()
		s.lruIndex = make(map[string]*list.Element)
	}
	return s
}

// memoryEntryWeight is the byte weight of one in-memory cache entry: the key,
// the stored (possibly compressed) data, and the per-entry overhead.
func memoryEntryWeight(key string, data []byte) int64 {
	return int64(len(key)) + int64(len(data)) + cacheEntryOverheadBytes
}

// bounded reports whether eviction is configured. Everything LRU-related is
// skipped when it is not.
func (s *InMemoryCacheStore) bounded() bool { return s.maxBytes > 0 || s.maxEntries > 0 }

func (s *InMemoryCacheStore) Get(key string) ([]byte, bool) {
	if s.bounded() {
		return s.getBounded(key)
	}

	s.mu.RLock()
	entry, exists := s.entries[key]
	s.mu.RUnlock()

	if !exists {
		return nil, false
	}
	if entry.hasTTL && time.Now().After(entry.expiresAt) {
		s.removeEntry(key)
		return nil, false
	}
	data, ok := s.decode(entry.data)
	if !ok {
		s.removeEntry(key)
		return nil, false
	}
	return data, true
}

// removeEntry drops an entry reached through the unbounded read path,
// subtracting its accounted size under the exclusive lock.
func (s *InMemoryCacheStore) removeEntry(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, exists := s.entries[key]
	if !exists {
		return
	}
	s.removeLocked(key, entry)
}

// getBounded takes the exclusive lock because a hit promotes the key in the LRU
// list, which is a write.
func (s *InMemoryCacheStore) getBounded(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, exists := s.entries[key]
	if !exists {
		return nil, false
	}

	if entry.hasTTL && time.Now().After(entry.expiresAt) {
		s.removeLocked(key, entry)
		return nil, false
	}

	data, ok := s.decode(entry.data)
	if !ok {
		s.removeLocked(key, entry)
		return nil, false
	}

	if elem, ok := s.lruIndex[key]; ok {
		s.lru.MoveToFront(elem)
	}

	return data, true
}

// removeLocked removes an entry from the map and LRU index and subtracts its
// accounted bytes. The caller holds the write lock.
func (s *InMemoryCacheStore) removeLocked(key string, entry memoryCacheEntry) {
	delete(s.entries, key)
	if elem, ok := s.lruIndex[key]; ok {
		s.lru.Remove(elem)
		delete(s.lruIndex, key)
	}
	s.totalBytes -= entry.size
}

// decode reverses the compression applied by Set, if any.
func (s *InMemoryCacheStore) decode(data []byte) ([]byte, bool) {
	if !s.compressionEnabled() {
		return data, true
	}
	decompressed, err := decompressData(data, s.compressionMethod())
	if err != nil {
		return nil, false
	}
	return decompressed, true
}

func (s *InMemoryCacheStore) Set(key string, value []byte, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data := value
	if s.compressionEnabled() {
		compressed, err := compressData(value, s.compressionMethod())
		if err == nil {
			data = compressed
		}
	}

	size := memoryEntryWeight(key, data)

	// An entry larger than an active byte budget cannot fit: drop any prior
	// value for the key and leave the other entries untouched.
	if s.maxBytes > 0 && size > s.maxBytes {
		if old, exists := s.entries[key]; exists {
			s.removeLocked(key, old)
		}
		return
	}

	entry := memoryCacheEntry{data: data, size: size}
	if ttl > 0 {
		entry.hasTTL = true
		entry.expiresAt = time.Now().Add(ttl)
	}

	if old, exists := s.entries[key]; exists {
		s.totalBytes -= old.size
	}
	s.totalBytes += entry.size
	s.entries[key] = entry

	if !s.bounded() {
		return
	}

	if elem, ok := s.lruIndex[key]; ok {
		s.lru.MoveToFront(elem)
	} else {
		s.lruIndex[key] = s.lru.PushFront(key)
	}

	s.evictLocked()
}

// evictLocked removes least-recently-used entries until both active bounds are
// satisfied.
func (s *InMemoryCacheStore) evictLocked() {
	for (s.maxBytes > 0 && s.totalBytes > s.maxBytes) || (s.maxEntries > 0 && s.lru.Len() > s.maxEntries) {
		back := s.lru.Back()
		if back == nil {
			break
		}
		evictKey, _ := back.Value.(string)
		evicted, exists := s.entries[evictKey]
		s.lru.Remove(back)
		delete(s.lruIndex, evictKey)
		if exists {
			delete(s.entries, evictKey)
			s.totalBytes -= evicted.size
		}
	}
}

func (s *InMemoryCacheStore) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = make(map[string]memoryCacheEntry)
	s.totalBytes = 0
	if s.bounded() {
		s.lruIndex = make(map[string]*list.Element)
		s.lru.Init()
	}
	return nil
}

func (s *InMemoryCacheStore) Close() error {
	return s.Flush()
}

func (s *InMemoryCacheStore) compressionEnabled() bool {
	return s.config != nil && s.config.Compression
}

func (s *InMemoryCacheStore) compressionMethod() CompressionMethod {
	if s.config != nil {
		return s.config.CompressionMethod
	}
	return GZIP
}
