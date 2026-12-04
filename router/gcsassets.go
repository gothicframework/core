package helpers

// The private-bucket asset handler: on the GCP CDN profile the deploy creates
// a private GCS bucket, grants the app's own service account objectViewer on
// it, and injects GOTHIC_ASSETS_BUCKET. This handler streams /public/* from
// that bucket, so the app is the single backend behind the load balancer and
// the Cloud CDN edge caches what the app's own Cache-Control headers allow.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

const (
	gcsXMLBase       = "https://storage.googleapis.com/"
	metadataTokenURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
)

// gcsAssetsHandler serves /public/* by streaming objects out of the named
// private bucket. The token comes from the instance metadata server (the
// service's own identity; no key file ever exists), the precompressed .br/.gz
// variants are negotiated like the runtimeassets registry does, and the
// Cache-Control mirrors the disk middleware's rules: immutable for
// images/fonts/media, a day with stale-while-revalidate for everything else.
func gcsAssetsHandler(bucket string) http.Handler {
	return gcsAssetsHandlerFor(gcsAssetsConfig{
		Bucket:    bucket,
		XMLBase:   gcsXMLBase,
		TokenURL:  metadataTokenURL,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
	})
}

// gcsAssetsConfig carries the endpoints the handler talks to, so tests can
// point it at httptest servers.
type gcsAssetsConfig struct {
	Bucket     string
	XMLBase    string
	TokenURL   string
	HTTPClient *http.Client
}

// gcsAssetsHandlerFor builds the handler over the given endpoints.
func gcsAssetsHandlerFor(cfg gcsAssetsConfig) http.Handler {
	tokens := &gcsTokenSource{cfg: cfg}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Strip "/public/" and refuse anything that tries to leave the asset
		// prefix: a raw path carrying ".." (or a Windows separator) is never
		// resolved into a different object, it is rejected.
		object := strings.TrimPrefix(r.URL.Path, "/public/")
		if strings.Contains(object, "..") || strings.Contains(object, "\\") {
			http.NotFound(w, r)
			return
		}
		object = strings.Trim(path.Clean("/"+object), "/")
		if object == "" {
			http.NotFound(w, r)
			return
		}

		token, err := tokens.bearer(r.Context())
		if err != nil {
			http.Error(w, "assets unavailable", http.StatusBadGateway)
			return
		}

		// Precompressed negotiation: prefer the brotli variant the deploy
		// uploaded, then gzip, then the plain object.
		for _, variant := range precompressedVariants(r.Header.Get("Accept-Encoding"), object) {
			if served := streamGCSObject(w, r, cfg, token, variant); served {
				return
			}
		}
		http.NotFound(w, r)
	})
}

// precompressedVariants orders the object names to try: the .br/.gz variants
// the deploy uploaded first (when the client accepts them), then the plain
// name. The returned names keep the stored object's own Content-Encoding.
func precompressedVariants(acceptEncoding, object string) []string {
	variants := []string{object}
	lower := strings.ToLower(acceptEncoding)
	switch {
	case strings.Contains(lower, "br"):
		variants = []string{object + ".br", object}
	case strings.Contains(lower, "gzip") || strings.Contains(lower, "deflate"):
		variants = []string{object + ".gz", object}
	}
	return variants
}

// streamGCSObject fetches one object and copies it to the client, passing the
// stored Content-Type/Content-Encoding/ETag/Last-Modified through and
// stamping the disk middleware's Cache-Control. It reports whether the object
// existed (a 404 leaves the response untouched so the next variant can be
// tried).
func streamGCSObject(w http.ResponseWriter, r *http.Request, cfg gcsAssetsConfig, token, object string) bool {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, cfg.XMLBase+cfg.Bucket+"/"+object, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		http.Error(w, "assets unavailable", http.StatusBadGateway)
		return true
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return false // try the next variant
	}
	if resp.StatusCode != http.StatusOK {
		http.Error(w, "assets unavailable", http.StatusBadGateway)
		return true
	}

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" {
		w.Header().Set("Content-Encoding", ce)
	}
	if etag := resp.Header.Get("ETag"); etag != "" {
		w.Header().Set("ETag", etag)
	}
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		w.Header().Set("Last-Modified", lm)
	}
	w.Header().Set("Cache-Control", gcsCacheControl(object))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, resp.Body)
	return true
}

// gcsCacheControl mirrors the deploy's own object headers. When the deploy
// stamps asset URLs (GOTHIC_ASSETS_VERSION), every /public/* name is
// immutable for a year: a new build changes the stamped URL, so the browser
// cache never pins stale content. Without the stamp, content the site cannot
// change without a new name (images, fonts, media) is immutable for a year
// and everything else revalidates after a day, serving stale while it
// refreshes. A precompressed variant caches under its plain name's rules.
func gcsCacheControl(object string) string {
	plain := strings.TrimSuffix(strings.TrimSuffix(object, ".br"), ".gz")
	if assetsVersion() != "" {
		return "public, max-age=31536000, immutable"
	}
	switch kind := mime.TypeByExtension(path.Ext(plain)); {
	case kind == "", strings.HasPrefix(kind, "text/html"):
		// Unknown and HTML-ish names take the safe, revalidating default.
		return "public, max-age=86400, stale-while-revalidate=604800"
	case strings.HasPrefix(kind, "image/"), strings.HasPrefix(kind, "video/"), strings.HasPrefix(kind, "audio/"), strings.HasPrefix(kind, "font/"):
		return "public, max-age=31536000, immutable"
	default:
		return "public, max-age=86400, stale-while-revalidate=604800"
	}
}

// gcsTokenSource fetches and caches the instance identity token, refreshing
// it five minutes before it expires.
type gcsTokenSource struct {
	cfg gcsAssetsConfig

	mu     sync.Mutex
	token  string
	expiry time.Time
}

// bearer returns a valid access token, fetching one from the metadata server
// when the cached copy is empty or about to expire.
func (t *gcsTokenSource) bearer(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Now().Before(t.expiry) {
		return t.token, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.cfg.TokenURL, nil)
	if err != nil {
		return "", fmt.Errorf("metadata token request: %w", err)
	}
	req.Header.Set("Metadata-Flavor", "Google")
	client := t.cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetching metadata token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token: status %d", resp.StatusCode)
	}
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("decoding metadata token: %w", err)
	}
	if body.AccessToken == "" {
		return "", fmt.Errorf("metadata token: empty access token")
	}
	t.token = body.AccessToken
	t.expiry = time.Now().Add(time.Duration(body.ExpiresIn-300) * time.Second)
	return t.token, nil
}
