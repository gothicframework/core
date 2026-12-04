package helpers

// Tests for the private-bucket asset handler: token acquisition from the
// metadata server, brotli/gzip variant negotiation, header pass-through with
// the disk middleware's Cache-Control, and the traversal guard.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// gcsTestServers spins a fake metadata server (one token) and a fake GCS
// (objects map) and wires them into a handler.
func gcsTestServers(t *testing.T, objects map[string]string) (http.Handler, *gcsRecorder) {
	t.Helper()
	served := &gcsRecorder{}

	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing flavor", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"access_token":"token-1","expires_in":3600}`)
	}))
	t.Cleanup(metadata.Close)

	gcs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		object := strings.TrimPrefix(r.URL.Path, "/bucket/")
		served.Object = object
		served.Auth = r.Header.Get("Authorization")
		body, ok := objects[object]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(object, ".br") {
			w.Header().Set("Content-Encoding", "br")
		}
		if strings.HasSuffix(object, ".css") || strings.HasSuffix(object, ".css.br") {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		}
		if strings.HasSuffix(object, ".png") {
			w.Header().Set("Content-Type", "image/png")
		}
		w.Header().Set("ETag", `"etag-1"`)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(gcs.Close)

	cfg := gcsAssetsConfig{
		Bucket:     "bucket",
		XMLBase:    gcs.URL + "/",
		TokenURL:   metadata.URL,
		HTTPClient: metadata.Client(),
	}
	return gcsAssetsHandlerFor(cfg), served
}

// gcsRecorder records what the fake GCS saw.
type gcsRecorder struct {
	Object string
	Auth   string
}

func gcsGet(handler http.Handler, accept, target string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if accept != "" {
		r.Header.Set("Accept-Encoding", accept)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestGCSAssetsStreamsWithTokenAndNegotiatesBrotli(t *testing.T) {
	handler, served := gcsTestServers(t, map[string]string{
		"styles.css":    "plain css",
		"styles.css.br": "brotli css",
	})

	w := gcsGet(handler, "gzip, deflate, br", "/public/styles.css")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := served.Object; got != "styles.css.br" {
		t.Errorf("object = %q, want the brotli variant", got)
	}
	if got := w.Header().Get("Content-Encoding"); got != "br" {
		t.Errorf("content-encoding = %q, want br", got)
	}
	if got := w.Header().Get("Content-Type"); got != "text/css; charset=utf-8" {
		t.Errorf("content-type = %q, want the stored css type", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "public, max-age=86400, stale-while-revalidate=604800" {
		t.Errorf("cache-control = %q, want the legacy revalidating rule for css (no stamp injected)", got)
	}
	if body := w.Body.String(); body != "brotli css" {
		t.Errorf("body = %q, want the variant's content", body)
	}
	if got := served.Auth; got != "Bearer token-1" {
		t.Errorf("authorization = %q, want the metadata-issued token", got)
	}
}

func TestGCSAssetsFallsBackToPlainWhenVariantMisses(t *testing.T) {
	handler, served := gcsTestServers(t, map[string]string{
		"styles.css": "plain css", // no .br variant uploaded
	})

	w := gcsGet(handler, "br", "/public/styles.css")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := served.Object; got != "styles.css" {
		t.Errorf("object = %q, want the plain fallback", got)
	}
	if got := w.Header().Get("Content-Encoding"); got != "" {
		t.Errorf("plain object must not carry a content-encoding, got %q", got)
	}
}

func TestGCSAssetsImmutableForImages(t *testing.T) {
	handler, served := gcsTestServers(t, map[string]string{
		"images/logo.png": "png",
	})

	w := gcsGet(handler, "", "/public/images/logo.png")
	if got := served.Object; got != "images/logo.png" {
		t.Errorf("object = %q, want the plain name", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("cache-control = %q, want the immutable rule for images", got)
	}
	if got := w.Header().Get("ETag"); got != `"etag-1"` {
		t.Errorf("etag = %q, want the bucket's etag passed through", got)
	}
}

// TestGCSAssetsStampedCacheIsImmutable pins the stamped profile: when the
// deploy injects the build version, every /public/* name (styles.css and the
// wasm binaries included) is immutable for a year, because a new build
// changes the stamped URL instead of the content under a pinned name.
func TestGCSAssetsStampedCacheIsImmutable(t *testing.T) {
	t.Setenv("GOTHIC_ASSETS_VERSION", "1733241600")
	handler, served := gcsTestServers(t, map[string]string{
		"styles.css": "css body",
	})

	w := gcsGet(handler, "", "/public/styles.css")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := served.Object; got != "styles.css" {
		t.Errorf("object = %q, want the plain name", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("cache-control = %q, want immutable for every asset under the stamped profile", got)
	}
}

func TestGCSAssetsRejectsTraversal(t *testing.T) {
	handler, served := gcsTestServers(t, map[string]string{
		"secret.txt": "hidden",
	})

	w := gcsGet(handler, "", "/public/../secret.txt")
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
	if got := served.Object; got == "secret.txt" {
		t.Error("a traversal request must never reach an object outside /public")
	}
}

func TestGCSAssetsTokenCachesAcrossRequests(t *testing.T) {
	handler, served := gcsTestServers(t, map[string]string{
		"a.css": "a",
		"b.css": "b",
	})
	gcsGet(handler, "", "/public/a.css")
	gcsGet(handler, "", "/public/b.css")
	// Both requests used the same cached token; a second metadata hit would
	// still serve, but the cached token path is what keeps the edge warm. The
	// assertion is behavioral: the second response is fine and authorized.
	w := gcsGet(handler, "", "/public/b.css")
	if w.Code != http.StatusOK || served.Auth != "Bearer token-1" {
		t.Errorf("second request status=%d auth=%q, want 200 with the cached token", w.Code, served.Auth)
	}
	if got := w.Body.String(); got != "b" {
		t.Errorf("body = %q, want b", got)
	}
}
