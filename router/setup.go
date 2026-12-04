package helpers

import (
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"
)

func noCacheMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		// Strip conditional headers so FileServer always returns 200 with fresh content.
		// Without this, FileServer honors If-None-Match / If-Modified-Since and returns
		// 304, causing the browser to use a stale cached version of CSS/JS/WASM files.
		r.Header.Del("If-None-Match")
		r.Header.Del("If-Modified-Since")
		next.ServeHTTP(w, r)
	})
}

// immutableCacheMiddleware marks content-hashed assets (those requested with a
// ?v=<hash> cache-buster, e.g. gothic-core.js) as immutable so browsers cache
// them for a year and never revalidate. A new CLI build changes the hash, hence
// the URL, so the cache is busted automatically. Requests without a ?v= param
// fall through to the FileServer's default ETag/Last-Modified handling.
func immutableCacheMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		next.ServeHTTP(w, r)
	})
}

// wasmEncodedResponseWriter forces Content-Type: application/wasm and the
// correct Content-Encoding for pre-compressed WASM files served by http.FileServer.
type wasmEncodedResponseWriter struct {
	http.ResponseWriter
	encoding string
}

func (w *wasmEncodedResponseWriter) Header() http.Header {
	h := w.ResponseWriter.Header()
	h.Set("Content-Type", "application/wasm")
	h.Set("Content-Encoding", w.encoding)
	return h
}

// wasmAwareFileServer wraps a file server so that .wasm.gz and .wasm.br requests
// get the correct Content-Type and Content-Encoding headers.
func wasmAwareFileServer(fileServer http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".wasm.gz"):
			fileServer.ServeHTTP(&wasmEncodedResponseWriter{w, "gzip"}, r)
		case strings.HasSuffix(r.URL.Path, ".wasm.br"):
			fileServer.ServeHTTP(&wasmEncodedResponseWriter{w, "br"}, r)
		default:
			fileServer.ServeHTTP(w, r)
		}
	})
}

// Setup initializes caching, static file serving, and registers routes.
// It reads the GOTHIC_MODE environment variable to determine dev vs production mode.
// In dev mode (GOTHIC_MODE=dev), LocalDevelopmentCache is used; in production, CacheStrategy is used.
func Setup(router chi.Router, config AppConfig, registerRoutes func(chi.Router)) {
	isDev := os.Getenv("GOTHIC_MODE") == "dev"

	cacheType := config.CacheStrategy
	if isDev {
		cacheType = config.LocalDevelopmentCache
		if cacheType == CACHE_CONTROL_HEADERS {
			cacheType = IN_MEMORY
		}
	}
	InitCache(cacheType, config.CacheConfig)

	if isDev {
		if store := getGlobalCacheStore(); store != nil {
			store.Flush()
		}
	}

	// Static /public/* serving. Dev ALWAYS serves fresh from disk (embed is a
	// build-time snapshot; hot reload and `gothic wasm` output must be live).
	// In non-dev: EMBEDDED serves from the baked-in embed.FS (single self-contained
	// binary), DISK serves from the sidecar ./public folder, the GCP CDN
	// profile streams /public/* from the private bucket the deploy created
	// (GOTHIC_ASSETS_BUCKET, injected by the deploy), and plain CDN mode
	// registers no handler (CloudFront/S3 serves the assets).
	switch {
	case isDev:
		fileServer := http.StripPrefix("/public/", http.FileServer(http.Dir("./public/")))
		router.Handle("/public/*", noCacheMiddleware(wasmAwareFileServer(fileServer)))
	case config.ServeStaticFiles == EMBEDDED && embeddedPublicFS != nil:
		slog.Info("application serving embedded public folder")
		fileServer := http.StripPrefix("/public/", http.FileServer(http.FS(embeddedPublicFS)))
		router.Handle("/public/*", immutableCacheMiddleware(wasmAwareFileServer(fileServer)))
	case config.ServeStaticFiles == DISK:
		slog.Info("application serving local public folder")
		fileServer := http.StripPrefix("/public/", http.FileServer(http.Dir("./public/")))
		router.Handle("/public/*", immutableCacheMiddleware(wasmAwareFileServer(fileServer)))
	case config.ServeStaticFiles == CDN && os.Getenv("GOTHIC_ASSETS_BUCKET") != "":
		bucket := os.Getenv("GOTHIC_ASSETS_BUCKET")
		slog.Info("application streaming public folder from the private assets bucket", "bucket", bucket)
		router.Handle("/public/*", gcsAssetsHandler(bucket))
	}

	// The deploy stamps /public/* asset URLs when it injects the build
	// version: pages must then revalidate in the browser so the fresh HTML
	// carries the new stamped URLs (a redeploy shows on a plain reload).
	// Targets without the stamp keep the default year-long browser TTL.
	if assetsVersion() != "" {
		applyAssetsStamping()
	}

	router.Group(registerRoutes)
}
