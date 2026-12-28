package helpers

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type localFileLRUEntry struct {
	hash string
	key  string
	size int64
}

// LocalFilesCacheStore implements the CacheStore interface on the local
// filesystem with least-recently-used eviction and a byte budget.
//
// The byte budget is resolved from CacheConfig.MaxBytes: a positive value is an
// explicit limit, zero uses DefaultCacheBudgetPercent of the free space
// available on the cache directory's filesystem (or DefaultCacheFallbackBytes
// when detection fails), and a negative value disables the byte bound. The
// entry-count bound is optional: a positive MaxEntries sets an explicit cap,
// while zero or a negative value applies no entry-count cap; both bounds are
// enforced together. Accounting uses the stored file size, so
// compression counts compressed bytes.
type LocalFilesCacheStore struct {
	basePath   string
	config     *CacheConfig
	mu         sync.RWMutex
	ttlMap     map[string]time.Time
	lru        *list.List
	lruIndex   map[string]*list.Element
	keyByHash  map[string]string
	maxEntries int
	maxBytes   int64
	totalBytes int64
}

func NewLocalFilesCacheStore(config *CacheConfig) (*LocalFilesCacheStore, error) {
	basePath := ".gothic-cache"
	if config != nil && config.CacheFilesPath != "" {
		basePath = config.CacheFilesPath
	}

	if err := os.MkdirAll(basePath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create cache directory %s: %w", basePath, err)
	}

	s := &LocalFilesCacheStore{
		basePath:   basePath,
		config:     config,
		ttlMap:     make(map[string]time.Time),
		maxEntries: resolveCacheMaxEntries(config),
		// Disk availability is detected after MkdirAll so basePath exists.
		maxBytes: resolveDiskMaxBytes(config, basePath),
	}
	if s.bounded() {
		s.lru = list.New()
		s.lruIndex = make(map[string]*list.Element)
		s.keyByHash = make(map[string]string)
		s.seedFromDisk()
	}
	return s, nil
}

func (s *LocalFilesCacheStore) bounded() bool { return s.maxBytes > 0 || s.maxEntries > 0 }

// seedFromDisk keeps the newest pre-existing regular cache files that fit both
// active bounds, deletes the rest, and seeds the in-memory LRU oldest to newest.
// An oversized or excess newest file is skipped without blocking older, smaller
// files. It is best-effort: unreadable entries are skipped and non-regular
// entries such as subdirectories are left untouched.
func (s *LocalFilesCacheStore) seedFromDisk() {
	entries, err := os.ReadDir(s.basePath)
	if err != nil {
		return
	}

	type cacheFile struct {
		name string
		size int64
		mod  time.Time
	}
	files := make([]cacheFile, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, cacheFile{name: entry.Name(), size: info.Size(), mod: info.ModTime()})
	}

	// Newest first: the newest files are kept while they fit both limits.
	sort.Slice(files, func(i, j int) bool {
		if files[i].mod.Equal(files[j].mod) {
			return files[i].name < files[j].name
		}
		return files[i].mod.After(files[j].mod)
	})

	kept := make([]cacheFile, 0, len(files))
	var keptBytes int64
	for _, file := range files {
		if s.maxEntries > 0 && len(kept) >= s.maxEntries {
			os.Remove(filepath.Join(s.basePath, file.name))
			continue
		}
		if s.maxBytes > 0 && file.size > s.maxBytes-keptBytes {
			os.Remove(filepath.Join(s.basePath, file.name))
			continue
		}
		kept = append(kept, file)
		keptBytes += file.size
	}

	// kept is newest-first; pushing oldest first leaves the newest at the front.
	for i := len(kept) - 1; i >= 0; i-- {
		file := kept[i]
		elem := s.lru.PushFront(localFileLRUEntry{hash: file.name, size: file.size})
		s.lruIndex[file.name] = elem
		s.keyByHash[file.name] = ""
	}
	s.totalBytes = keptBytes
}

func (s *LocalFilesCacheStore) hashKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

func (s *LocalFilesCacheStore) filePath(key string) string {
	return filepath.Join(s.basePath, s.hashKey(key))
}

func (s *LocalFilesCacheStore) Get(key string) ([]byte, bool) {
	hash := s.hashKey(key)
	s.mu.Lock()
	if expiresAt, hasTTL := s.ttlMap[key]; hasTTL && time.Now().After(expiresAt) {
		s.removeFileLocked(hash, key)
		s.mu.Unlock()
		return nil, false
	}
	s.mu.Unlock()

	data, err := os.ReadFile(filepath.Join(s.basePath, hash))
	if err != nil {
		s.mu.Lock()
		s.removeFileLocked(hash, key)
		s.mu.Unlock()
		return nil, false
	}

	if s.compressionEnabled() {
		decompressed, err := decompressData(data, s.compressionMethod())
		if err != nil {
			s.mu.Lock()
			s.removeFileLocked(hash, key)
			s.mu.Unlock()
			return nil, false
		}
		data = decompressed
	}

	s.mu.Lock()
	s.promoteLocked(hash, key)
	s.mu.Unlock()
	return data, true
}

func (s *LocalFilesCacheStore) Set(key string, value []byte, ttl time.Duration) {
	data := value
	if s.compressionEnabled() {
		compressed, err := compressData(value, s.compressionMethod())
		if err == nil {
			data = compressed
		}
	}

	hash := s.hashKey(key)
	path := filepath.Join(s.basePath, hash)
	newSize := int64(len(data))

	s.mu.Lock()
	defer s.mu.Unlock()

	// Data larger than an active byte budget is never stored: drop any prior
	// entry for the key and leave the other entries untouched.
	if s.maxBytes > 0 && newSize > s.maxBytes {
		s.removeFileLocked(hash, key)
		return
	}

	oldSize, hadOld := s.existingSizeLocked(hash)
	if err := os.WriteFile(path, data, 0644); err != nil {
		return
	}
	if hadOld {
		s.totalBytes -= oldSize
	}
	s.totalBytes += newSize

	if ttl > 0 {
		s.ttlMap[key] = time.Now().Add(ttl)
	} else {
		delete(s.ttlMap, key)
	}

	if !s.bounded() {
		return
	}

	entry := localFileLRUEntry{hash: hash, key: key, size: newSize}
	if elem, ok := s.lruIndex[hash]; ok {
		elem.Value = entry
		s.lru.MoveToFront(elem)
	} else {
		s.lruIndex[hash] = s.lru.PushFront(entry)
	}
	s.keyByHash[hash] = key
	s.evictLocked()
}

// existingSizeLocked reports the stored size of hash when it is known from the
// LRU index or stat, so an overwrite adjusts the accounted total.
func (s *LocalFilesCacheStore) existingSizeLocked(hash string) (int64, bool) {
	if elem, ok := s.lruIndex[hash]; ok {
		if entry, ok := elem.Value.(localFileLRUEntry); ok {
			return entry.size, true
		}
	}
	info, err := os.Stat(filepath.Join(s.basePath, hash))
	if err != nil || !info.Mode().IsRegular() {
		return 0, false
	}
	return info.Size(), true
}

// evictLocked removes least-recently-used entries until both active bounds are
// satisfied, deleting each evicted file, its index entries, and its TTL entry.
func (s *LocalFilesCacheStore) evictLocked() {
	for (s.maxBytes > 0 && s.totalBytes > s.maxBytes) || (s.maxEntries > 0 && s.lru.Len() > s.maxEntries) {
		back := s.lru.Back()
		if back == nil {
			break
		}
		evicted, _ := back.Value.(localFileLRUEntry)
		s.lru.Remove(back)
		delete(s.lruIndex, evicted.hash)
		delete(s.keyByHash, evicted.hash)
		if evicted.key != "" {
			delete(s.ttlMap, evicted.key)
		}
		s.totalBytes -= evicted.size
		os.Remove(filepath.Join(s.basePath, evicted.hash))
	}
}

// removeIndexLocked deletes the in-memory index entries for hash and reports
// the tracked size when an LRU entry supplied it.
func (s *LocalFilesCacheStore) removeIndexLocked(hash, key string) (size int64, indexed bool) {
	if key == "" {
		key = s.keyByHash[hash]
	}
	if elem, ok := s.lruIndex[hash]; ok {
		if entry, ok := elem.Value.(localFileLRUEntry); ok {
			size = entry.size
		}
		indexed = true
		s.lru.Remove(elem)
		delete(s.lruIndex, hash)
	}
	delete(s.keyByHash, hash)
	if key != "" {
		delete(s.ttlMap, key)
	}
	return size, indexed
}

// removeFileLocked removes the cache file for hash along with its index entry
// and subtracts its accounted bytes.
func (s *LocalFilesCacheStore) removeFileLocked(hash, key string) {
	size, indexed := s.removeIndexLocked(hash, key)
	path := filepath.Join(s.basePath, hash)
	if !indexed {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			size = info.Size()
		}
	}
	s.totalBytes -= size
	os.Remove(path)
}

func (s *LocalFilesCacheStore) promoteLocked(hash, key string) {
	if s.lru == nil || s.lruIndex == nil {
		return
	}
	elem, ok := s.lruIndex[hash]
	if !ok {
		return
	}
	entry, _ := elem.Value.(localFileLRUEntry)
	entry.hash = hash
	if key != "" {
		entry.key = key
		s.keyByHash[hash] = key
	}
	elem.Value = entry
	s.lru.MoveToFront(elem)
}

func (s *LocalFilesCacheStore) Flush() error {
	s.mu.Lock()
	s.ttlMap = make(map[string]time.Time)
	s.totalBytes = 0
	if s.bounded() {
		s.lru = list.New()
		s.lruIndex = make(map[string]*list.Element)
		s.keyByHash = make(map[string]string)
	}
	s.mu.Unlock()
	entries, err := os.ReadDir(s.basePath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		os.Remove(filepath.Join(s.basePath, entry.Name()))
	}
	return nil
}

func (s *LocalFilesCacheStore) Close() error {
	return s.Flush()
}

func (s *LocalFilesCacheStore) compressionEnabled() bool {
	return s.config != nil && s.config.Compression
}

func (s *LocalFilesCacheStore) compressionMethod() CompressionMethod {
	if s.config != nil {
		return s.config.CompressionMethod
	}
	return GZIP
}
