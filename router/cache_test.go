package helpers

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// TestMain pins automatic budget detection so tests never depend on the host's
// memory, cgroup limits, or free disk space. Tests exercising automatic budgets
// override the seams explicitly with withCacheDetection.
func TestMain(m *testing.M) {
	memoryLimitBytesFunc = func() int64 { return int64(1) << 40 }
	diskAvailableBytesFunc = func(string) int64 { return int64(1) << 40 }
	os.Exit(m.Run())
}

func withCacheDetectionFuncs(t *testing.T, memory func() int64, disk func(string) int64) {
	t.Helper()
	prevMemory, prevDisk := memoryLimitBytesFunc, diskAvailableBytesFunc
	memoryLimitBytesFunc = memory
	diskAvailableBytesFunc = disk
	t.Cleanup(func() {
		memoryLimitBytesFunc = prevMemory
		diskAvailableBytesFunc = prevDisk
	})
}

func withCacheDetection(t *testing.T, memoryBytes, diskBytes int64) {
	t.Helper()
	withCacheDetectionFuncs(t,
		func() int64 { return memoryBytes },
		func(string) int64 { return diskBytes },
	)
}

func writeCacheFile(t *testing.T, path string, size int, mod time.Time) {
	t.Helper()
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), size), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestInMemoryCacheStore(t *testing.T) {
	store := NewInMemoryCacheStore(nil)

	// Test set and get
	store.Set("key1", []byte("hello"), 0)
	data, ok := store.Get("key1")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if !bytes.Equal(data, []byte("hello")) {
		t.Errorf("expected 'hello', got '%s'", string(data))
	}

	// Test cache miss
	_, ok = store.Get("nonexistent")
	if ok {
		t.Error("expected cache miss for nonexistent key")
	}

	// Test TTL expiry
	store.Set("expire", []byte("temp"), 50*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	_, ok = store.Get("expire")
	if ok {
		t.Error("expected cache miss after TTL expiry")
	}

	// Test no expiry (TTL = 0)
	store.Set("forever", []byte("persistent"), 0)
	time.Sleep(10 * time.Millisecond)
	_, ok = store.Get("forever")
	if !ok {
		t.Error("expected cache hit for entry with no TTL")
	}

	store.Close()
}

func TestInMemoryCacheStoreWithGzipCompression(t *testing.T) {
	config := &CacheConfig{Compression: true, CompressionMethod: GZIP}
	store := NewInMemoryCacheStore(config)

	original := []byte("<html><body>Hello World</body></html>")
	store.Set("key", original, 0)
	data, ok := store.Get("key")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if !bytes.Equal(data, original) {
		t.Errorf("decompressed data doesn't match original")
	}
}

func TestInMemoryCacheStoreWithBrotliCompression(t *testing.T) {
	config := &CacheConfig{Compression: true, CompressionMethod: BROTLI}
	store := NewInMemoryCacheStore(config)

	original := []byte("<html><body>Hello World Brotli</body></html>")
	store.Set("key", original, 0)
	data, ok := store.Get("key")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if !bytes.Equal(data, original) {
		t.Errorf("decompressed brotli data doesn't match original")
	}
}

func TestLocalFilesCacheStore(t *testing.T) {
	tmpDir := t.TempDir()
	config := &CacheConfig{CacheFilesPath: tmpDir}

	store, err := NewLocalFilesCacheStore(config)
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	// Test set and get
	store.Set("key1", []byte("file-data"), 0)
	data, ok := store.Get("key1")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if !bytes.Equal(data, []byte("file-data")) {
		t.Errorf("expected 'file-data', got '%s'", string(data))
	}

	// Test cache miss
	_, ok = store.Get("nonexistent")
	if ok {
		t.Error("expected cache miss")
	}

	// Test TTL expiry
	store.Set("expire", []byte("temp"), 50*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	_, ok = store.Get("expire")
	if ok {
		t.Error("expected cache miss after TTL expiry")
	}
}

func TestLocalFilesCacheStoreWithCompression(t *testing.T) {
	tmpDir := t.TempDir()
	config := &CacheConfig{CacheFilesPath: tmpDir, Compression: true}

	store, err := NewLocalFilesCacheStore(config)
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	original := []byte("<html><body>Compressed File Data</body></html>")
	store.Set("key", original, 0)
	data, ok := store.Get("key")
	if !ok {
		t.Fatal("expected cache hit")
	}
	if !bytes.Equal(data, original) {
		t.Errorf("decompressed data doesn't match original")
	}
}

func TestBuildCacheStore(t *testing.T) {
	// CACHE_CONTROL_HEADERS -> InMemoryCacheStore (handlers skip it via Cache-Control headers)
	store := buildCacheStore(CACHE_CONTROL_HEADERS, nil)
	if _, ok := store.(*InMemoryCacheStore); !ok {
		t.Error("CACHE_CONTROL_HEADERS should return InMemoryCacheStore")
	}

	// IN_MEMORY -> InMemoryCacheStore
	store = buildCacheStore(IN_MEMORY, nil)
	if _, ok := store.(*InMemoryCacheStore); !ok {
		t.Error("IN_MEMORY should return InMemoryCacheStore")
	}

	// REDIS without config -> fallback to InMemoryCacheStore
	store = buildCacheStore(REDIS, nil)
	if _, ok := store.(*InMemoryCacheStore); !ok {
		t.Error("REDIS without config should fallback to InMemoryCacheStore")
	}

	// LOCAL_FILES -> LocalFilesCacheStore
	tmpDir := t.TempDir()
	store = buildCacheStore(LOCAL_FILES, &CacheConfig{CacheFilesPath: tmpDir})
	if _, ok := store.(*LocalFilesCacheStore); !ok {
		t.Error("LOCAL_FILES should return LocalFilesCacheStore")
	}
}

func TestCompressDecompressGzip(t *testing.T) {
	original := []byte("Hello, this is test data for compression!")

	compressed, err := compressData(original, GZIP)
	if err != nil {
		t.Fatalf("gzip compress error: %v", err)
	}
	decompressed, err := decompressData(compressed, GZIP)
	if err != nil {
		t.Fatalf("gzip decompress error: %v", err)
	}
	if !bytes.Equal(original, decompressed) {
		t.Error("gzip round-trip failed")
	}
}

func TestCompressDecompressBrotli(t *testing.T) {
	original := []byte("Hello, this is test data for brotli compression!")

	compressed, err := compressData(original, BROTLI)
	if err != nil {
		t.Fatalf("brotli compress error: %v", err)
	}
	decompressed, err := decompressData(compressed, BROTLI)
	if err != nil {
		t.Fatalf("brotli decompress error: %v", err)
	}
	if !bytes.Equal(original, decompressed) {
		t.Error("brotli round-trip failed")
	}
}

func TestCompressDecompressDefaultIsGzip(t *testing.T) {
	original := []byte("Testing default compression method")

	compressed, err := compressData(original, GZIP)
	if err != nil {
		t.Fatalf("default compress error: %v", err)
	}
	decompressed, err := decompressData(compressed, GZIP)
	if err != nil {
		t.Fatalf("default decompress error: %v", err)
	}
	if !bytes.Equal(original, decompressed) {
		t.Error("default compression round-trip failed")
	}
}

func TestCacheTypeZeroValueIsCACHE_CONTROL_HEADERS(t *testing.T) {
	var ct CacheType
	if ct != CACHE_CONTROL_HEADERS {
		t.Errorf("zero value of CacheType should be CACHE_CONTROL_HEADERS, got %d", ct)
	}
}

func TestInitCache(t *testing.T) {
	resetGlobalCache()

	InitCache(IN_MEMORY, &CacheConfig{Compression: true, CompressionMethod: GZIP})

	store := getGlobalCacheStore()
	if _, ok := store.(*InMemoryCacheStore); !ok {
		t.Error("expected InMemoryCacheStore after InitCache with IN_MEMORY")
	}

	cacheType := getGlobalCacheType()
	if cacheType != IN_MEMORY {
		t.Errorf("expected IN_MEMORY, got %d", cacheType)
	}

	// Calling InitCache again should be a no-op (already initialized)
	InitCache(REDIS, nil)
	cacheType = getGlobalCacheType()
	if cacheType != IN_MEMORY {
		t.Error("InitCache should be a no-op after first call")
	}

	resetGlobalCache()
}

func TestGlobalCacheInitialization(t *testing.T) {
	resetGlobalCache()

	// Use InitCache directly instead of relying on file-based config
	InitCache(IN_MEMORY, nil)

	store := getGlobalCacheStore()
	if _, ok := store.(*InMemoryCacheStore); !ok {
		t.Error("expected InMemoryCacheStore for in_memory config")
	}

	cacheType := getGlobalCacheType()
	if cacheType != IN_MEMORY {
		t.Errorf("expected IN_MEMORY, got %d", cacheType)
	}

	resetGlobalCache()
}

func TestGlobalCacheDefaultsCACHE_CONTROL_HEADERS(t *testing.T) {
	// Without calling InitCache, lazy fallback should default to CACHE_CONTROL_HEADERS
	resetGlobalCache()

	store := getGlobalCacheStore()
	if _, ok := store.(*InMemoryCacheStore); !ok {
		t.Error("expected InMemoryCacheStore for default CACHE_CONTROL_HEADERS config")
	}

	cacheType := getGlobalCacheType()
	if cacheType != CACHE_CONTROL_HEADERS {
		t.Errorf("expected CACHE_CONTROL_HEADERS cache type, got %d", cacheType)
	}

	resetGlobalCache()
}

// --- Setup() tests ---

func TestSetupDevModeDefaults(t *testing.T) {
	resetGlobalCache()
	t.Setenv("GOTHIC_MODE", "dev")

	r := chi.NewRouter()
	Setup(r, AppConfig{
		CacheStrategy:         CACHE_CONTROL_HEADERS,
		LocalDevelopmentCache: IN_MEMORY,
	}, func(r chi.Router) {})

	cacheType := getGlobalCacheType()
	if cacheType != IN_MEMORY {
		t.Errorf("expected IN_MEMORY in dev mode, got %d", cacheType)
	}

	resetGlobalCache()
}

func TestSetupDevModeDefaultsZeroValue(t *testing.T) {
	// When LocalDevelopmentCache is zero value (CACHE_CONTROL_HEADERS), Setup should
	// override it to IN_MEMORY in dev mode.
	resetGlobalCache()
	t.Setenv("GOTHIC_MODE", "dev")

	r := chi.NewRouter()
	Setup(r, AppConfig{
		CacheStrategy: CACHE_CONTROL_HEADERS,
		// LocalDevelopmentCache not set → zero value = CACHE_CONTROL_HEADERS
	}, func(r chi.Router) {})

	cacheType := getGlobalCacheType()
	if cacheType != IN_MEMORY {
		t.Errorf("expected IN_MEMORY when LocalDevelopmentCache is zero value in dev mode, got %d", cacheType)
	}

	resetGlobalCache()
}

func TestSetupProdModeDefaults(t *testing.T) {
	resetGlobalCache()
	t.Setenv("GOTHIC_MODE", "")

	r := chi.NewRouter()
	Setup(r, AppConfig{
		CacheStrategy:         CACHE_CONTROL_HEADERS,
		LocalDevelopmentCache: IN_MEMORY,
	}, func(r chi.Router) {})

	cacheType := getGlobalCacheType()
	if cacheType != CACHE_CONTROL_HEADERS {
		t.Errorf("expected CACHE_CONTROL_HEADERS in prod mode, got %d", cacheType)
	}

	resetGlobalCache()
}

func TestSetupExplicitDevOverride(t *testing.T) {
	resetGlobalCache()
	t.Setenv("GOTHIC_MODE", "dev")

	r := chi.NewRouter()
	Setup(r, AppConfig{
		CacheStrategy:         CACHE_CONTROL_HEADERS,
		LocalDevelopmentCache: REDIS,
	}, func(r chi.Router) {})

	// REDIS without config falls back to in-memory, but the type should still be REDIS
	cacheType := getGlobalCacheType()
	if cacheType != REDIS {
		t.Errorf("expected REDIS in dev mode with explicit override, got %d", cacheType)
	}

	resetGlobalCache()
}

func TestSetupDevServesPublicFolder(t *testing.T) {
	resetGlobalCache()
	t.Setenv("GOTHIC_MODE", "dev")

	r := chi.NewRouter()
	Setup(r, AppConfig{
		ServeStaticFiles: CDN,
	}, func(r chi.Router) {})

	// The /public/* route should be registered in dev mode
	req := httptest.NewRequest("GET", "/public/test.css", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// We expect a 404 (file doesn't exist) rather than 405 (method not allowed),
	// which proves the route IS registered.
	if rec.Code == http.StatusMethodNotAllowed {
		t.Error("expected /public/* route to be registered in dev mode")
	}

	resetGlobalCache()
}

func TestSetupProdNoPublicFolder(t *testing.T) {
	resetGlobalCache()
	t.Setenv("GOTHIC_MODE", "")

	r := chi.NewRouter()
	Setup(r, AppConfig{
		ServeStaticFiles: CDN,
	}, func(r chi.Router) {})

	// The /public/* route should NOT be registered in prod mode with CDN
	req := httptest.NewRequest("GET", "/public/test.css", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for /public/* in prod mode with CDN, got %d", rec.Code)
	}

	resetGlobalCache()
}

func TestSetupDiskServesPublicFolder(t *testing.T) {
	resetGlobalCache()
	t.Setenv("GOTHIC_MODE", "")

	r := chi.NewRouter()
	Setup(r, AppConfig{
		ServeStaticFiles: DISK,
	}, func(r chi.Router) {})

	// The /public/* route should be registered even in prod mode with DISK
	req := httptest.NewRequest("GET", "/public/test.css", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// We expect a 404 (file doesn't exist) rather than 405 (method not allowed),
	// which proves the route IS registered.
	if rec.Code == http.StatusMethodNotAllowed {
		t.Error("expected /public/* route to be registered in prod mode with DISK")
	}

	resetGlobalCache()
}

// --- Cache byte-budget and LRU tests ---

func TestMemoryEntryWeight(t *testing.T) {
	if cacheEntryOverheadBytes != 64 {
		t.Fatalf("cacheEntryOverheadBytes = %d, want 64", cacheEntryOverheadBytes)
	}
	if got, want := memoryEntryWeight("key", []byte("value")), int64(3+5+64); got != want {
		t.Errorf("memoryEntryWeight = %d, want %d", got, want)
	}
}

func TestBudgetFromAvailable(t *testing.T) {
	cases := []struct {
		name      string
		available int64
		want      int64
	}{
		{"zero falls back", 0, DefaultCacheFallbackBytes},
		{"negative falls back", -1, DefaultCacheFallbackBytes},
		{"1 GiB floors to 10 percent", 1 << 30, 107374182},
		{"100 bytes", 100, 10},
		{"nine bytes clamps to one", 9, 1},
		{"one byte clamps to one", 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := budgetFromAvailable(tc.available); got != tc.want {
				t.Errorf("budgetFromAvailable(%d) = %d, want %d", tc.available, got, tc.want)
			}
		})
	}
}

func TestMinPositiveInt64(t *testing.T) {
	cases := []struct {
		name string
		a, b int64
		want int64
	}{
		{"both zero", 0, 0, 0},
		{"only a", 5, 0, 5},
		{"only b", 0, 5, 5},
		{"negative ignored", -5, 7, 7},
		{"smaller a", 5, 7, 5},
		{"smaller b", 7, 5, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := minPositiveInt64(tc.a, tc.b); got != tc.want {
				t.Errorf("minPositiveInt64(%d, %d) = %d, want %d", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestInMemoryCacheStoreAutoBudgetFromMemoryLimit(t *testing.T) {
	withCacheDetection(t, 1<<30, 0)
	store := NewInMemoryCacheStore(nil)
	if store.maxBytes != 107374182 {
		t.Fatalf("auto maxBytes = %d, want 107374182 (10%% of 1 GiB, floored)", store.maxBytes)
	}
	if store.maxEntries != 0 {
		t.Errorf("default maxEntries = %d, want 0 (no entry-count cap)", store.maxEntries)
	}
	if !store.bounded() {
		t.Error("auto byte budget must make the store bounded")
	}
	if store.lru == nil || store.lruIndex == nil {
		t.Fatal("auto byte budget must allocate LRU structures")
	}

	zeroConfig := NewInMemoryCacheStore(&CacheConfig{})
	if zeroConfig.maxBytes != 107374182 {
		t.Errorf("zero-config maxBytes = %d, want 107374182", zeroConfig.maxBytes)
	}

	explicit := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 12345})
	if explicit.maxBytes != 12345 {
		t.Errorf("explicit MaxBytes resolved to %d, want 12345", explicit.maxBytes)
	}

	unbounded := NewInMemoryCacheStore(&CacheConfig{MaxBytes: -1, MaxEntries: -1})
	if unbounded.maxBytes != 0 || unbounded.maxEntries != 0 || unbounded.bounded() {
		t.Errorf("negative MaxBytes and MaxEntries resolved to maxBytes=%d maxEntries=%d bounded=%v, want 0, 0, false", unbounded.maxBytes, unbounded.maxEntries, unbounded.bounded())
	}
}

func TestInMemoryCacheStoreAutoBudgetFallbackWhenUndetected(t *testing.T) {
	withCacheDetection(t, 0, 0)
	store := NewInMemoryCacheStore(&CacheConfig{})
	if store.maxBytes != DefaultCacheFallbackBytes {
		t.Fatalf("fallback maxBytes = %d, want %d", store.maxBytes, DefaultCacheFallbackBytes)
	}
	if store.maxEntries != 0 || !store.bounded() {
		t.Errorf("fallback store maxEntries=%d bounded=%v, want 0 and true", store.maxEntries, store.bounded())
	}
}

func TestInMemoryCacheStoreByteBudgetEvictsLRU(t *testing.T) {
	withCacheDetection(t, 0, 0)
	// Each entry weighs key(1) + value(5) + overhead(64) = 70 bytes.
	store := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 140})
	store.Set("a", []byte("aaaaa"), 0)
	store.Set("b", []byte("bbbbb"), 0)
	if store.totalBytes != 140 {
		t.Fatalf("totalBytes after two entries = %d, want 140", store.totalBytes)
	}

	store.Set("c", []byte("ccccc"), 0) // evicts "a" (least recently used)
	if _, ok := store.Get("a"); ok {
		t.Error("expected 'a' to be evicted by the byte budget")
	}
	if store.totalBytes != 140 {
		t.Errorf("totalBytes after eviction = %d, want 140", store.totalBytes)
	}
	for _, k := range []string{"b", "c"} {
		got, ok := store.Get(k)
		if !ok || string(got) != string(bytes.Repeat([]byte(k), 5)) {
			t.Errorf("Get(%q) = %q, %v; want repeated %q, true", k, got, ok, k)
		}
	}
	store.Close()
}

func TestInMemoryCacheStoreByteBudgetPromotesOnGet(t *testing.T) {
	withCacheDetection(t, 0, 0)
	store := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 140})
	store.Set("a", []byte("aaaaa"), 0)
	store.Set("b", []byte("bbbbb"), 0)
	if _, ok := store.Get("a"); !ok {
		t.Fatal("expected 'a' before eviction")
	}

	store.Set("c", []byte("ccccc"), 0) // evicts "b" after "a" was promoted
	if _, ok := store.Get("b"); ok {
		t.Error("expected 'b' to be evicted after 'a' was promoted")
	}
	for _, k := range []string{"a", "c"} {
		if got, ok := store.Get(k); !ok || string(got) != string(bytes.Repeat([]byte(k), 5)) {
			t.Errorf("Get(%q) = %q, %v; want repeated %q, true", k, got, ok, k)
		}
	}
	if store.totalBytes != 140 {
		t.Errorf("totalBytes = %d, want 140", store.totalBytes)
	}
	store.Close()
}

func TestInMemoryCacheStoreByteBudgetUpdateAdjustsTotal(t *testing.T) {
	withCacheDetection(t, 0, 0)
	store := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 200})
	store.Set("a", []byte("1"), 0)    // 66
	store.Set("b", []byte("2222"), 0) // 69
	if store.totalBytes != 135 {
		t.Fatalf("totalBytes = %d, want 135", store.totalBytes)
	}

	store.Set("a", []byte("1234567890"), 0) // 75 replaces 66 => 144
	if store.totalBytes != 144 {
		t.Errorf("totalBytes after overwrite = %d, want 144", store.totalBytes)
	}

	store.Set("c", []byte("x"), 0) // 66 => 210 > 200; "a" was refreshed, so "b" is evicted (69)
	if store.totalBytes != 141 {
		t.Errorf("totalBytes after eviction = %d, want 141", store.totalBytes)
	}
	if _, ok := store.Get("b"); ok {
		t.Error("expected 'b' to be evicted after overwrite refreshed 'a'")
	}
	if got, ok := store.Get("a"); !ok || string(got) != "1234567890" {
		t.Errorf("Get(a) = %q, %v; want updated value", got, ok)
	}
	if got, ok := store.Get("c"); !ok || string(got) != "x" {
		t.Errorf("Get(c) = %q, %v; want x", got, ok)
	}
	store.Close()
}

func TestInMemoryCacheStoreByteBudgetTTLExpirySubtractsBytes(t *testing.T) {
	withCacheDetection(t, 0, 0)
	store := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 1000})
	store.Set("expire", []byte("temp"), 50*time.Millisecond)
	store.Set("keep", []byte("stay"), 0)
	keepSize := memoryEntryWeight("keep", []byte("stay"))
	expireSize := memoryEntryWeight("expire", []byte("temp"))
	if store.totalBytes != keepSize+expireSize {
		t.Fatalf("totalBytes = %d, want %d", store.totalBytes, keepSize+expireSize)
	}

	time.Sleep(100 * time.Millisecond)
	if _, ok := store.Get("expire"); ok {
		t.Fatal("expected expired entry to miss")
	}
	if store.totalBytes != keepSize {
		t.Errorf("totalBytes after TTL expiry = %d, want %d", store.totalBytes, keepSize)
	}
	if _, exists := store.entries["expire"]; exists {
		t.Error("expired entry must be removed from the map")
	}
	if _, indexed := store.lruIndex["expire"]; indexed {
		t.Error("expired entry must be removed from the LRU index")
	}
	if got, ok := store.Get("keep"); !ok || string(got) != "stay" {
		t.Errorf("Get(keep) = %q, %v; want stay, true", got, ok)
	}
	store.Close()
}

func TestInMemoryCacheStoreFailedDecodeRemovesAndSubtracts(t *testing.T) {
	withCacheDetection(t, 0, 0)
	cases := []struct {
		name string
		cfg  *CacheConfig
	}{
		{"bounded", &CacheConfig{MaxBytes: 1000, Compression: true}},
		{"unbounded", &CacheConfig{MaxBytes: -1, MaxEntries: -1, Compression: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := NewInMemoryCacheStore(tc.cfg)
			store.Set("key", []byte("original"), 0)
			if store.totalBytes == 0 {
				t.Fatal("expected accounted bytes after Set")
			}

			store.mu.Lock()
			entry := store.entries["key"]
			entry.data = []byte("not valid compressed data")
			store.entries["key"] = entry
			store.mu.Unlock()

			if _, ok := store.Get("key"); ok {
				t.Fatal("expected failed decode to miss")
			}
			if store.totalBytes != 0 {
				t.Errorf("totalBytes after failed decode = %d, want 0", store.totalBytes)
			}
			if _, exists := store.entries["key"]; exists {
				t.Error("failed decode must remove the entry from the map")
			}
			if store.lruIndex != nil {
				if _, indexed := store.lruIndex["key"]; indexed {
					t.Error("failed decode must remove the entry from the LRU index")
				}
			}
		})
	}
}

func TestInMemoryCacheStoreSkipsOversizedEntry(t *testing.T) {
	withCacheDetection(t, 0, 0)
	store := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 150})
	store.Set("keep", []byte("1"), 0) // 69
	store.Set("x", []byte("2"), 0)    // 66; total 135
	if store.totalBytes != 135 {
		t.Fatalf("totalBytes = %d, want 135", store.totalBytes)
	}

	// A new key larger than the budget is skipped without evicting others.
	store.Set("big", make([]byte, 100), 0) // 167 > 150
	if _, ok := store.Get("big"); ok {
		t.Error("oversized entry must not be stored")
	}
	if _, ok := store.Get("keep"); !ok {
		t.Error("oversized entry must not evict existing entries")
	}
	if _, ok := store.Get("x"); !ok {
		t.Error("oversized entry must not evict existing entries")
	}
	if store.totalBytes != 135 {
		t.Errorf("totalBytes after skipped insert = %d, want 135", store.totalBytes)
	}

	// An oversized overwrite drops the prior entry for that key.
	store.Set("x", make([]byte, 100), 0)
	if _, ok := store.Get("x"); ok {
		t.Error("oversized overwrite must remove the prior entry")
	}
	if _, ok := store.Get("keep"); !ok {
		t.Error("oversized overwrite must not evict other entries")
	}
	if store.totalBytes != 69 {
		t.Errorf("totalBytes after oversized overwrite = %d, want 69", store.totalBytes)
	}
	store.Close()
}

func TestInMemoryCacheStoreNegativeMaxBytesIsUnbounded(t *testing.T) {
	withCacheDetection(t, 0, 0)
	store := NewInMemoryCacheStore(&CacheConfig{MaxBytes: -1, MaxEntries: -1})
	if store.maxBytes != 0 || store.maxEntries != 0 || store.bounded() {
		t.Fatalf("negative MaxBytes and MaxEntries resolved to maxBytes=%d maxEntries=%d bounded=%v", store.maxBytes, store.maxEntries, store.bounded())
	}
	if store.lru != nil || store.lruIndex != nil {
		t.Error("explicitly unbounded store must not allocate LRU structures")
	}

	total := 1200
	var wantBytes int64
	for i := 0; i < total; i++ {
		key := fmt.Sprintf("key-%d", i)
		store.Set(key, []byte(key), 0)
		wantBytes += memoryEntryWeight(key, []byte(key))
	}
	for i := 0; i < total; i++ {
		key := fmt.Sprintf("key-%d", i)
		got, ok := store.Get(key)
		if !ok || string(got) != key {
			t.Fatalf("Get(%q) = %q, %v; want key (unbounded store)", key, got, ok)
		}
	}
	if store.totalBytes != wantBytes {
		t.Errorf("totalBytes = %d, want %d", store.totalBytes, wantBytes)
	}
	store.Close()
}

func TestInMemoryCacheStoreNegativeMaxEntriesLeavesByteBudgetActive(t *testing.T) {
	withCacheDetection(t, 1000, 0) // 10% => 100-byte budget
	store := NewInMemoryCacheStore(&CacheConfig{MaxEntries: -1})
	if store.maxBytes != 100 || store.maxEntries != 0 || !store.bounded() {
		t.Fatalf("resolved maxBytes=%d maxEntries=%d bounded=%v, want 100, 0, true", store.maxBytes, store.maxEntries, store.bounded())
	}

	store.Set("a", []byte("1"), 0) // 66
	store.Set("b", []byte("1"), 0) // 66 => 132 > 100, evicts "a"
	if _, ok := store.Get("a"); ok {
		t.Error("expected byte budget to evict 'a'")
	}
	if _, ok := store.Get("b"); !ok {
		t.Error("expected 'b' to survive")
	}
	if store.totalBytes != 66 {
		t.Errorf("totalBytes = %d, want 66", store.totalBytes)
	}
	store.Close()
}

func TestInMemoryCacheStoreMaxEntriesStillCapsCount(t *testing.T) {
	withCacheDetection(t, 0, 0)
	store := NewInMemoryCacheStore(&CacheConfig{MaxBytes: -1, MaxEntries: 3})
	if store.maxBytes != 0 || store.maxEntries != 3 {
		t.Fatalf("resolved maxBytes=%d maxEntries=%d, want 0, 3", store.maxBytes, store.maxEntries)
	}
	if store.lru == nil || store.lruIndex == nil {
		t.Fatal("positive MaxEntries must allocate LRU structures")
	}

	store.Set("a", []byte("a"), 0)
	store.Set("b", []byte("b"), 0)
	store.Set("c", []byte("c"), 0)
	store.Set("d", []byte("d"), 0) // evicts "a"
	if _, ok := store.Get("a"); ok {
		t.Error("expected 'a' evicted by MaxEntries")
	}
	for _, k := range []string{"b", "c", "d"} {
		if got, ok := store.Get(k); !ok || string(got) != k {
			t.Errorf("Get(%q) = %q, %v; want %q, true", k, got, ok, k)
		}
	}
	if store.totalBytes != 3*66 {
		t.Errorf("totalBytes = %d, want %d", store.totalBytes, 3*66)
	}
	store.Close()
}

func TestInMemoryCacheStoreCombinedByteAndEntryBounds(t *testing.T) {
	withCacheDetection(t, 0, 0)

	// Byte budget allows four entries of weight 66; the entry cap of 2 binds.
	entryBound := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 300, MaxEntries: 2})
	for _, k := range []string{"a", "b", "c"} {
		entryBound.Set(k, []byte("v"), 0)
	}
	if entryBound.lru.Len() != 2 || entryBound.totalBytes != 2*66 {
		t.Errorf("entry-bound store lruLen=%d totalBytes=%d, want 2 and %d", entryBound.lru.Len(), entryBound.totalBytes, 2*66)
	}
	if _, ok := entryBound.Get("a"); ok {
		t.Error("expected 'a' evicted when the entry cap binds")
	}

	// Entry cap of 10 does not bind; the 100-byte budget does.
	byteBound := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 100, MaxEntries: 10})
	for _, k := range []string{"a", "b"} {
		byteBound.Set(k, []byte("v"), 0)
	}
	if byteBound.lru.Len() != 1 || byteBound.totalBytes != 66 {
		t.Errorf("byte-bound store lruLen=%d totalBytes=%d, want 1 and 66", byteBound.lru.Len(), byteBound.totalBytes)
	}
	if _, ok := byteBound.Get("a"); ok {
		t.Error("expected 'a' evicted when the byte budget binds")
	}
	if _, ok := byteBound.Get("b"); !ok {
		t.Error("expected 'b' to survive")
	}
}

func TestInMemoryCacheStoreMaxEntriesZeroHasNoEntryCap(t *testing.T) {
	withCacheDetection(t, int64(1)<<40, 0) // ~109 GiB automatic byte budget
	store := NewInMemoryCacheStore(&CacheConfig{MaxEntries: 0})
	if store.maxEntries != 0 {
		t.Fatalf("MaxEntries=0 resolved to %d, want 0 (no entry-count cap)", store.maxEntries)
	}
	if store.maxBytes != 109951162777 {
		t.Fatalf("auto maxBytes = %d, want 109951162777", store.maxBytes)
	}

	// With no explicit entry cap, 1100 tiny entries all fit inside the byte budget.
	for i := 0; i < 1100; i++ {
		store.Set(fmt.Sprintf("k-%d", i), []byte("v"), 0)
	}
	for _, key := range []string{"k-0", "k-1099"} {
		if got, ok := store.Get(key); !ok || string(got) != "v" {
			t.Errorf("Get(%q) = %q, %v; want v, true", key, got, ok)
		}
	}
	if store.lru.Len() != 1100 {
		t.Errorf("lruLen = %d, want 1100 with no entry-count cap", store.lru.Len())
	}
	store.Close()
}

// TestInMemoryCacheStoreUnboundedSkipsLRUBookkeeping pins that a store with
// neither bound allocates no LRU structures. Maintaining them would cost an
// element and an index entry per key, plus an exclusive lock on every read, to
// order a list nothing ever evicts from.
func TestInMemoryCacheStoreUnboundedSkipsLRUBookkeeping(t *testing.T) {
	withCacheDetection(t, 0, 0)
	unbounded := NewInMemoryCacheStore(&CacheConfig{MaxBytes: -1, MaxEntries: -1})
	if unbounded.lru != nil || unbounded.lruIndex != nil {
		t.Error("explicitly unbounded store must not allocate LRU structures")
	}
	unbounded.Set("a", []byte("1"), 0)
	if got, ok := unbounded.Get("a"); !ok || string(got) != "1" {
		t.Errorf("unbounded Get = %q, %v; want \"1\", true", got, ok)
	}

	byteBounded := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 1000})
	if byteBounded.lru == nil || byteBounded.lruIndex == nil {
		t.Error("byte-bounded store must allocate LRU structures")
	}

	entryBounded := NewInMemoryCacheStore(&CacheConfig{MaxBytes: -1, MaxEntries: 2})
	if entryBounded.lru == nil || entryBounded.lruIndex == nil {
		t.Error("entry-bounded store must allocate LRU structures")
	}

	defaultStore := NewInMemoryCacheStore(&CacheConfig{})
	if defaultStore.lru == nil || defaultStore.lruIndex == nil {
		t.Error("default store must allocate LRU structures")
	}
	if defaultStore.maxEntries != 0 {
		t.Errorf("default store maxEntries = %d, want 0", defaultStore.maxEntries)
	}
}

func TestInMemoryCacheStoreFlushResetsAccounting(t *testing.T) {
	withCacheDetection(t, 0, 0)
	store := NewInMemoryCacheStore(&CacheConfig{MaxBytes: 1000})
	store.Set("a", []byte("1"), 0)
	store.Set("b", []byte("2"), 0)
	if store.totalBytes == 0 {
		t.Fatal("expected accounted bytes before Flush")
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if store.totalBytes != 0 || len(store.entries) != 0 || len(store.lruIndex) != 0 || store.lru.Len() != 0 {
		t.Errorf("Flush left state: totalBytes=%d entries=%d lruIndex=%d lruLen=%d",
			store.totalBytes, len(store.entries), len(store.lruIndex), store.lru.Len())
	}
}

// TestInMemoryCacheStoreConcurrentReads exercises the shared-lock read path of
// the explicitly unbounded store. Run with -race, it fails if a reader mutates
// state.
func TestInMemoryCacheStoreConcurrentReads(t *testing.T) {
	store := NewInMemoryCacheStore(&CacheConfig{MaxBytes: -1, MaxEntries: -1})
	for i := 0; i < 50; i++ {
		store.Set(strconv.Itoa(i), []byte(strconv.Itoa(i)), 0)
	}

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if got, ok := store.Get(strconv.Itoa(i % 50)); !ok || string(got) != strconv.Itoa(i%50) {
					t.Errorf("concurrent Get(%d) = %q, %v", i%50, got, ok)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// --- LocalFilesCacheStore byte-budget and LRU bounds ---

func TestLocalFilesCacheStoreAutoBudgetFromDiskDetection(t *testing.T) {
	withCacheDetection(t, 0, 1<<30)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	if store.maxBytes != 107374182 {
		t.Fatalf("auto maxBytes = %d, want 107374182 (10%% of 1 GiB, floored)", store.maxBytes)
	}
	if store.maxEntries != 0 {
		t.Errorf("default maxEntries = %d, want 0 (no entry-count cap)", store.maxEntries)
	}
	if !store.bounded() {
		t.Error("auto byte budget must make the store bounded")
	}
	if store.lru == nil || store.lruIndex == nil || store.keyByHash == nil {
		t.Fatal("auto byte budget must allocate LRU structures")
	}
	if store.totalBytes != 0 {
		t.Errorf("new store totalBytes = %d, want 0", store.totalBytes)
	}
}

func TestLocalFilesCacheStoreAutoBudgetFallbackWhenUndetected(t *testing.T) {
	withCacheDetection(t, 0, 0)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	if store.maxBytes != DefaultCacheFallbackBytes {
		t.Fatalf("fallback maxBytes = %d, want %d", store.maxBytes, DefaultCacheFallbackBytes)
	}
	if store.maxEntries != 0 || !store.bounded() || store.lru == nil {
		t.Errorf("fallback store maxEntries=%d bounded=%v lruNil=%v, want 0, true, false", store.maxEntries, store.bounded(), store.lru == nil)
	}
}

func TestLocalFilesCacheStoreExplicitMaxBytesWins(t *testing.T) {
	withCacheDetection(t, 0, 1<<30)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: 5000})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	if store.maxBytes != 5000 {
		t.Errorf("explicit MaxBytes resolved to %d, want 5000", store.maxBytes)
	}
}

func TestLocalFilesCacheStoreNegativeMaxBytesUnbounded(t *testing.T) {
	withCacheDetection(t, 0, 1<<30)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: -1, MaxEntries: -1})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	if store.maxBytes != 0 || store.maxEntries != 0 || store.bounded() {
		t.Fatalf("negative MaxBytes and MaxEntries resolved to maxBytes=%d maxEntries=%d bounded=%v", store.maxBytes, store.maxEntries, store.bounded())
	}
	if store.lru != nil || store.lruIndex != nil || store.keyByHash != nil {
		t.Error("explicitly unbounded file store must not allocate LRU structures")
	}

	store.Set("a", []byte("1"), 0)
	store.Set("b", []byte("2"), 0)
	for _, k := range []string{"a", "b"} {
		if got, ok := store.Get(k); !ok || string(got) != map[string]string{"a": "1", "b": "2"}[k] {
			t.Errorf("Get(%q) = %q, %v", k, got, ok)
		}
	}
	if store.totalBytes != 2 {
		t.Errorf("totalBytes = %d, want 2", store.totalBytes)
	}
}

func TestLocalFilesCacheStoreDiskDetectionRunsAfterMkdirAll(t *testing.T) {
	tmpRoot := t.TempDir()
	cachePath := filepath.Join(tmpRoot, "nested", "cache")
	var seenPath string
	var dirExisted bool
	withCacheDetectionFuncs(t,
		func() int64 { return 0 },
		func(p string) int64 {
			seenPath = p
			info, err := os.Stat(p)
			dirExisted = err == nil && info.IsDir()
			return 1 << 30
		},
	)

	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: cachePath})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	if seenPath != cachePath {
		t.Errorf("disk detector path = %q, want %q", seenPath, cachePath)
	}
	if !dirExisted {
		t.Error("disk detection must run after MkdirAll creates the cache directory")
	}
	if store.maxBytes != 107374182 {
		t.Errorf("maxBytes = %d, want 107374182", store.maxBytes)
	}
}

func TestLocalFilesCacheStoreByteBudgetEvictsLRU(t *testing.T) {
	withCacheDetection(t, 0, 0)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: 250})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	store.Set("a", bytes.Repeat([]byte("a"), 100), 0)
	store.Set("b", bytes.Repeat([]byte("b"), 100), 0)
	if store.totalBytes != 200 {
		t.Fatalf("totalBytes after two files = %d, want 200", store.totalBytes)
	}

	store.Set("c", bytes.Repeat([]byte("c"), 100), 0) // total 300 > 250, evicts "a"
	if _, ok := store.Get("a"); ok {
		t.Error("expected 'a' to be evicted by the byte budget")
	}
	if _, err := os.Stat(filepath.Join(tmpDir, store.hashKey("a"))); !os.IsNotExist(err) {
		t.Errorf("expected evicted file removed, stat err = %v", err)
	}
	if store.totalBytes != 200 {
		t.Errorf("totalBytes after eviction = %d, want 200", store.totalBytes)
	}
	for _, tc := range []struct {
		key   string
		value byte
	}{{"b", 'b'}, {"c", 'c'}} {
		got, ok := store.Get(tc.key)
		if !ok || len(got) != 100 || got[0] != tc.value {
			t.Errorf("Get(%q) = len %d first %q ok=%v; want 100 bytes of %q", tc.key, len(got), got, ok, tc.value)
		}
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("expected 2 cache files after eviction, got %d", len(entries))
	}
}

func TestLocalFilesCacheStoreByteBudgetPromotesOnGet(t *testing.T) {
	withCacheDetection(t, 0, 0)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: 200})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	store.Set("a", bytes.Repeat([]byte("a"), 100), 0)
	store.Set("b", bytes.Repeat([]byte("b"), 100), 0)
	if _, ok := store.Get("a"); !ok {
		t.Fatal("expected 'a' before eviction")
	}

	store.Set("c", bytes.Repeat([]byte("c"), 100), 0) // evicts "b" after "a" was promoted
	if _, ok := store.Get("b"); ok {
		t.Error("expected 'b' to be evicted after 'a' was promoted")
	}
	for _, k := range []string{"a", "c"} {
		got, ok := store.Get(k)
		if !ok || len(got) != 100 || got[0] != k[0] {
			t.Errorf("Get(%q) = len %d ok=%v; want 100 bytes of %q", k, len(got), ok, k)
		}
	}
	if store.totalBytes != 200 {
		t.Errorf("totalBytes = %d, want 200", store.totalBytes)
	}
}

func TestLocalFilesCacheStoreByteBudgetOverwriteAccountsSize(t *testing.T) {
	withCacheDetection(t, 0, 0)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: 250})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	store.Set("a", bytes.Repeat([]byte("a"), 100), 0)
	store.Set("b", bytes.Repeat([]byte("b"), 100), 0)
	if store.totalBytes != 200 {
		t.Fatalf("totalBytes = %d, want 200", store.totalBytes)
	}

	store.Set("a", bytes.Repeat([]byte("A"), 140), 0) // replaces 100 with 140 => 240 total
	if store.totalBytes != 240 {
		t.Fatalf("totalBytes after overwrite = %d, want 240", store.totalBytes)
	}

	store.Set("c", bytes.Repeat([]byte("c"), 20), 0) // 260 > 250, evicts "b" (100) => 160
	if _, ok := store.Get("b"); ok {
		t.Error("expected 'b' to be evicted")
	}
	if got, ok := store.Get("a"); !ok || len(got) != 140 || got[0] != 'A' {
		t.Errorf("Get(a) = len %d first %q ok=%v; want 140 bytes of A", len(got), got, ok)
	}
	if got, ok := store.Get("c"); !ok || len(got) != 20 || got[0] != 'c' {
		t.Errorf("Get(c) = len %d first %q ok=%v; want 20 bytes of c", len(got), got, ok)
	}
	if store.totalBytes != 160 {
		t.Errorf("totalBytes after eviction = %d, want 160", store.totalBytes)
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("expected 2 cache files, got %d", len(entries))
	}
}

func TestLocalFilesCacheStoreSkipsOversizedData(t *testing.T) {
	withCacheDetection(t, 0, 0)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: 150})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	store.Set("keep", bytes.Repeat([]byte("k"), 100), 0)
	store.Set("x", bytes.Repeat([]byte("x"), 50), 0)
	if store.totalBytes != 150 {
		t.Fatalf("totalBytes = %d, want 150", store.totalBytes)
	}

	// Oversized new key is skipped without touching existing files.
	store.Set("big", bytes.Repeat([]byte("b"), 200), 0)
	if _, ok := store.Get("big"); ok {
		t.Error("oversized data must not be stored")
	}
	if store.totalBytes != 150 {
		t.Errorf("totalBytes after skipped insert = %d, want 150", store.totalBytes)
	}

	// Oversized overwrite removes the prior file and index entry for the key.
	store.Set("x", bytes.Repeat([]byte("x"), 200), 0)
	if _, ok := store.Get("x"); ok {
		t.Error("oversized overwrite must remove the prior entry")
	}
	if _, err := os.Stat(filepath.Join(tmpDir, store.hashKey("x"))); !os.IsNotExist(err) {
		t.Errorf("expected prior file removed on oversized overwrite, stat err = %v", err)
	}
	if got, ok := store.Get("keep"); !ok || len(got) != 100 {
		t.Errorf("Get(keep) = len %d ok=%v; want 100 bytes", len(got), ok)
	}
	if store.totalBytes != 100 {
		t.Errorf("totalBytes after oversized overwrite = %d, want 100", store.totalBytes)
	}
}

func TestLocalFilesCacheStoreByteBudgetTTLExpirySubtracts(t *testing.T) {
	withCacheDetection(t, 0, 0)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: 1000})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	store.Set("expire", []byte("temp"), 50*time.Millisecond)
	store.Set("keep", []byte("stay"), 0)
	if store.totalBytes != 8 {
		t.Fatalf("totalBytes = %d, want 8", store.totalBytes)
	}

	time.Sleep(100 * time.Millisecond)
	if _, ok := store.Get("expire"); ok {
		t.Fatal("expected expired entry to miss")
	}
	if store.totalBytes != 4 {
		t.Errorf("totalBytes after TTL expiry = %d, want 4", store.totalBytes)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, store.hashKey("expire"))); !os.IsNotExist(err) {
		t.Errorf("expected expired file removed, stat err = %v", err)
	}

	store.mu.RLock()
	_, indexed := store.lruIndex[store.hashKey("expire")]
	_, hasTTL := store.ttlMap["expire"]
	store.mu.RUnlock()
	if indexed || hasTTL {
		t.Errorf("expired entry left index state: indexed=%v hasTTL=%v", indexed, hasTTL)
	}
	if got, ok := store.Get("keep"); !ok || string(got) != "stay" {
		t.Errorf("Get(keep) = %q, %v; want stay, true", got, ok)
	}
}

func TestLocalFilesCacheStoreFlushResetsAccounting(t *testing.T) {
	withCacheDetection(t, 0, 0)
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: 1000})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	store.Set("a", []byte("1"), 0)
	store.Set("b", []byte("2"), 0)
	if store.totalBytes != 2 {
		t.Fatalf("totalBytes = %d, want 2", store.totalBytes)
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if store.totalBytes != 0 || store.lru.Len() != 0 || len(store.lruIndex) != 0 || len(store.keyByHash) != 0 {
		t.Errorf("Flush left state: totalBytes=%d lruLen=%d lruIndex=%d keyByHash=%d",
			store.totalBytes, store.lru.Len(), len(store.lruIndex), len(store.keyByHash))
	}
}

func TestLocalFilesCacheStoreNegativeMaxEntriesUnbounded(t *testing.T) {
	tmpDir := t.TempDir()
	for _, name := range []string{"pre-1", "pre-2", "pre-3"} {
		if err := os.WriteFile(filepath.Join(tmpDir, name), []byte("preexisting"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: -1, MaxEntries: -1})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	if store.maxBytes != 0 || store.maxEntries != 0 || store.lru != nil || store.lruIndex != nil {
		t.Fatal("negative MaxBytes and MaxEntries must opt out of LRU structures")
	}

	for _, name := range []string{"pre-1", "pre-2", "pre-3"} {
		if _, err := os.Stat(filepath.Join(tmpDir, name)); err != nil {
			t.Errorf("unbounded store must not trim existing file %s: %v", name, err)
		}
	}

	keys := []string{"a", "b", "c", "d", "e", "f"}
	for _, key := range keys {
		store.Set(key, []byte(key), 0)
	}
	for _, key := range keys {
		if got, ok := store.Get(key); !ok || string(got) != key {
			t.Errorf("unbounded Get(%q) = %q, %v; want %q, true", key, got, ok, key)
		}
	}
	if store.totalBytes != 6 {
		t.Errorf("totalBytes = %d, want 6", store.totalBytes)
	}
}

func TestLocalFilesCacheStoreMaxEntriesLRU(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: -1, MaxEntries: 3})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	store.Set("a", []byte("a"), 0)
	store.Set("b", []byte("b"), 0)
	store.Set("c", []byte("c"), 0)
	store.Set("d", []byte("d"), 0) // evicts "a" (oldest)

	if _, ok := store.Get("a"); ok {
		t.Error("expected 'a' to be evicted")
	}
	for _, k := range []string{"b", "c", "d"} {
		if data, ok := store.Get(k); !ok || string(data) != k {
			t.Errorf("Get(%q) = %q, %v; want %q, true", k, data, ok, k)
		}
	}

	// Promote "b", then insert "e" so "c" becomes the oldest and is evicted.
	store.Get("b")
	store.Set("e", []byte("e"), 0)
	if _, ok := store.Get("c"); ok {
		t.Error("expected 'c' to be evicted after 'b' was promoted")
	}
	for _, k := range []string{"b", "d", "e"} {
		if data, ok := store.Get(k); !ok || string(data) != k {
			t.Errorf("Get(%q) = %q, %v; want %q, true", k, data, ok, k)
		}
	}

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Errorf("expected 3 cache files after eviction, got %d", len(entries))
	}
	if store.totalBytes != 3 {
		t.Errorf("totalBytes = %d, want 3", store.totalBytes)
	}
}

func TestLocalFilesCacheStoreTTLExpiryClearsIndex(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: -1, MaxEntries: 3})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	store.Set("expire", []byte("temp"), 50*time.Millisecond)
	store.Set("keep", []byte("stay"), 0)
	time.Sleep(100 * time.Millisecond)

	if _, ok := store.Get("expire"); ok {
		t.Fatal("expected cache miss after TTL expiry")
	}

	store.mu.RLock()
	lruLen := store.lru.Len()
	_, indexed := store.lruIndex[store.hashKey("expire")]
	_, hasTTL := store.ttlMap["expire"]
	store.mu.RUnlock()
	if lruLen != 1 || indexed || hasTTL {
		t.Errorf("expired entry left index state: lruLen=%d indexed=%v hasTTL=%v", lruLen, indexed, hasTTL)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, store.hashKey("expire"))); !os.IsNotExist(err) {
		t.Errorf("expected expired cache file removed, stat err = %v", err)
	}
	if got, ok := store.Get("keep"); !ok || string(got) != "stay" {
		t.Errorf("expected surviving entry, got %q, %v", got, ok)
	}
}

func TestLocalFilesCacheStoreEvictionClearsTTL(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: -1, MaxEntries: 2})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	store.Set("a", []byte("a"), time.Hour)
	store.Set("b", []byte("b"), time.Hour)
	store.Set("c", []byte("c"), time.Hour) // evicts "a"

	store.mu.RLock()
	_, hasA := store.ttlMap["a"]
	_, hasB := store.ttlMap["b"]
	_, hasC := store.ttlMap["c"]
	store.mu.RUnlock()
	if hasA {
		t.Error("evicted entry must be removed from ttlMap")
	}
	if !hasB || !hasC {
		t.Errorf("expected surviving TTL entries, hasB=%v hasC=%v", hasB, hasC)
	}
}

func TestLocalFilesCacheStoreStartupTrimsOldestBeyondBound(t *testing.T) {
	tmpDir := t.TempDir()
	oldPath := filepath.Join(tmpDir, "old")
	midPath := filepath.Join(tmpDir, "mid")
	newPath := filepath.Join(tmpDir, "new")
	for _, path := range []string{oldPath, midPath, newPath} {
		if err := os.WriteFile(path, []byte("data"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	for i, path := range []string{oldPath, midPath, newPath} {
		mod := now.Add(time.Duration(i-3) * time.Hour)
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	subdir := filepath.Join(tmpDir, "nested")
	if err := os.Mkdir(subdir, 0755); err != nil {
		t.Fatal(err)
	}

	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: -1, MaxEntries: 2})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("expected oldest file removed on startup trim, stat err = %v", err)
	}
	for _, path := range []string{midPath, newPath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected %s to survive startup trim: %v", path, err)
		}
	}
	if info, err := os.Stat(subdir); err != nil || !info.IsDir() {
		t.Errorf("expected subdirectory preserved, info=%v err=%v", info, err)
	}

	store.mu.RLock()
	lruLen := store.lru.Len()
	_, hasMid := store.lruIndex["mid"]
	_, hasNew := store.lruIndex["new"]
	store.mu.RUnlock()
	if lruLen != 2 || !hasMid || !hasNew {
		t.Errorf("unexpected seeded LRU state: len=%d hasMid=%v hasNew=%v", lruLen, hasMid, hasNew)
	}
	if store.totalBytes != 8 {
		t.Errorf("seeded totalBytes = %d, want 8", store.totalBytes)
	}
}

func TestLocalFilesCacheStoreStartupTrimRespectsByteLimit(t *testing.T) {
	withCacheDetection(t, 0, 0)
	tmpDir := t.TempDir()
	now := time.Now()
	oldPath := filepath.Join(tmpDir, "old")
	midPath := filepath.Join(tmpDir, "mid")
	newPath := filepath.Join(tmpDir, "new")
	writeCacheFile(t, oldPath, 40, now.Add(-3*time.Hour))
	writeCacheFile(t, midPath, 40, now.Add(-2*time.Hour))
	writeCacheFile(t, newPath, 40, now.Add(-1*time.Hour))

	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: 100})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Errorf("expected oldest file removed by startup byte trim, stat err = %v", err)
	}
	for _, path := range []string{midPath, newPath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected %s to survive startup byte trim: %v", path, err)
		}
	}
	if store.totalBytes != 80 {
		t.Errorf("seeded totalBytes = %d, want 80", store.totalBytes)
	}

	store.mu.RLock()
	lruLen := store.lru.Len()
	front := store.lru.Front().Value.(localFileLRUEntry)
	back := store.lru.Back().Value.(localFileLRUEntry)
	store.mu.RUnlock()
	if lruLen != 2 || front.hash != "new" || back.hash != "mid" {
		t.Errorf("unexpected LRU order: len=%d front=%q back=%q", lruLen, front.hash, back.hash)
	}
	if front.size != 40 || back.size != 40 {
		t.Errorf("seeded sizes front=%d back=%d, want 40 and 40", front.size, back.size)
	}
}

func TestLocalFilesCacheStoreStartupTrimSkipsOversizedNewest(t *testing.T) {
	withCacheDetection(t, 0, 0)
	tmpDir := t.TempDir()
	now := time.Now()
	newestPath := filepath.Join(tmpDir, "newest")
	olderPath := filepath.Join(tmpDir, "older")
	oldestPath := filepath.Join(tmpDir, "oldest")
	writeCacheFile(t, newestPath, 500, now.Add(-1*time.Hour))
	writeCacheFile(t, olderPath, 40, now.Add(-2*time.Hour))
	writeCacheFile(t, oldestPath, 40, now.Add(-3*time.Hour))

	store, err := NewLocalFilesCacheStore(&CacheConfig{CacheFilesPath: tmpDir, MaxBytes: 100})
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	if _, err := os.Stat(newestPath); !os.IsNotExist(err) {
		t.Errorf("expected oversized newest file removed, stat err = %v", err)
	}
	for _, path := range []string{olderPath, oldestPath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected %s to survive (oversized newest must not block older files): %v", path, err)
		}
	}
	if store.totalBytes != 80 {
		t.Errorf("seeded totalBytes = %d, want 80", store.totalBytes)
	}

	store.mu.RLock()
	lruLen := store.lru.Len()
	front := store.lru.Front().Value.(localFileLRUEntry)
	back := store.lru.Back().Value.(localFileLRUEntry)
	store.mu.RUnlock()
	if lruLen != 2 || front.hash != "older" || back.hash != "oldest" {
		t.Errorf("unexpected LRU order: len=%d front=%q back=%q", lruLen, front.hash, back.hash)
	}
}
