package helpers

import (
	"bytes"
	"context"
	"embed"
	"encoding/gob"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"
	helpers "github.com/gothicframework/core/render"
)

// routesGenTemplateFS embeds the generator template for src/routes/routes_gen.go.
// Pre-v2.17 CLIs seeded this onto disk under `.gothicCli/templates/routes_gen.go`
// where users could (in theory) edit it. In practice nobody ever did, and drift
// between the CLI's expectations and the on-disk copy caused silent breakage,
// so it now lives inside the CLI binary.
//
//go:embed routes_gen.go.tmpl
var routesGenTemplateFS embed.FS

const routesGenTemplatePath = "routes_gen.go.tmpl"

type ConfigType int

const (
	// UNSET is the zero value: a route must choose ISR, STATIC, or DYNAMIC
	// explicitly. Keeping a distinct unset value lets registration reject a
	// forgotten Type instead of silently treating it as ISR.
	UNSET ConfigType = iota
	ISR
	STATIC
	DYNAMIC
)

type HttpMethod int

const (
	GET HttpMethod = iota
	POST
	PUT
	PATCH
	DELETE
)

// WasmCompiler selects the WASM build toolchain for a route.
type WasmCompiler int

const (
	GothicTinyGo WasmCompiler = iota // default: embedded TinyGo binary
	LocalTinyGo                      // system tinygo binary in PATH
	Golang                           // GOOS=js GOARCH=wasm standard Go compiler
)

type RouteConfig[T any] struct {
	Type            ConfigType
	HttpMethod      HttpMethod
	RevalidateInSec int
	Middleware      func(w http.ResponseWriter, r *http.Request) T
	// ClientSideState, if non-nil, marks this route as having a WASM reactive state
	// function.  The CLI extracts the function body and compiles it with TinyGo.
	// The function is never called server-side; it only needs to compile.
	ClientSideState func()
	// WasmCompression sets the compression algorithm for the compiled WASM output.
	// Defaults to GZIP (zero value). Options: GZIP, BROTLI.
	WasmCompression CompressionMethod
	// WasmCompiler selects the WASM build toolchain. Defaults to GothicTinyGo.
	WasmCompiler WasmCompiler
	// Multiplexed, when true, makes every placement of this component type on a
	// page share ONE WASM instance via scope register/unregister instead of
	// instantiating the binary once per placement. Opt-in and additive: the
	// default (false) path is byte-identical to the per-placement behavior.
	// Collapses the N-per-row leak case (N per-row WASM instances → 1 instance).
	// Topic managers are never multiplexed.
	Multiplexed bool
	// Path is the HTTP route path, set automatically by RegisterRoute.
	// Use it with StatefulComponentOf to avoid hardcoding path strings.
	Path string
}

var DefaultConfig = RouteConfig[any]{
	Type:       STATIC,
	HttpMethod: GET,
	Middleware: func(w http.ResponseWriter, r *http.Request) any {
		return nil
	},
}

var DefaultApiConfig = ApiRouteConfig{
	HttpMethod: GET,
	Type:       DYNAMIC,
}

// validateRouteConfig rejects a route whose cache configuration is invalid:
// Type must be chosen explicitly; RevalidateInSec is only available for ISR
// and must be positive there.
func validateRouteConfig(kind string, configType ConfigType, revalidateInSec int, httpPath string) {
	switch configType {
	case UNSET:
		if revalidateInSec != 0 {
			panic(fmt.Sprintf("gothic: %s route %q sets RevalidateInSec but Type is not set; RevalidateInSec is only available for Type ISR — set Type: routes.ISR", kind, httpPath))
		}
		panic(fmt.Sprintf("gothic: %s route %q has no Type configured; set Type STATIC, DYNAMIC, or ISR with RevalidateInSec > 0", kind, httpPath))
	case ISR:
		if revalidateInSec <= 0 {
			panic(fmt.Sprintf("gothic: %s route %q is ISR but RevalidateInSec is %d; RevalidateInSec must be > 0 for Type ISR", kind, httpPath, revalidateInSec))
		}
	case STATIC, DYNAMIC:
		if revalidateInSec != 0 {
			panic(fmt.Sprintf("gothic: %s route %q sets RevalidateInSec but Type is %s; RevalidateInSec is only available for Type ISR", kind, httpPath, configTypeName(configType)))
		}
	default:
		panic(fmt.Sprintf("gothic: %s route %q has invalid Type %d; set Type STATIC, DYNAMIC, or ISR", kind, httpPath, int(configType)))
	}
}

func (config *RouteConfig[T]) RegisterRoute(r chi.Router, httpPath string, component func(T) templ.Component) {
	validateRouteConfig("page", config.Type, config.RevalidateInSec, httpPath)
	config.Path = httpPath
	wrapped := component
	if config.ClientSideState != nil {
		wasmName := WasmOutputName(httpPath)
		compression := config.WasmCompression
		compiler := config.WasmCompiler
		multiplexed := config.Multiplexed
		wrapped = func(props T) templ.Component {
			return &wasmInjectedComponent{inner: component(props), wasmName: wasmName, compression: compression, compiler: compiler, multiplexed: multiplexed}
		}
	}
	handler := config.resolveHandler(httpPath, wrapped)

	switch config.HttpMethod {
	case GET:
		r.Get(httpPath, handler)
	case POST:
		r.Post(httpPath, handler)
	case PUT:
		r.Put(httpPath, handler)
	case PATCH:
		r.Patch(httpPath, handler)
	case DELETE:
		r.Delete(httpPath, handler)
	}
}

// wasmInjectedComponent wraps a templ.Component and injects the WASM bootstrap
// script before </body> in the rendered HTML.
type wasmInjectedComponent struct {
	inner       templ.Component
	wasmName    string
	compression CompressionMethod
	compiler    WasmCompiler
	multiplexed bool
}

func (c *wasmInjectedComponent) Render(ctx context.Context, w io.Writer) error {
	var buf bytes.Buffer
	if err := c.inner.Render(ctx, &buf); err != nil {
		return err
	}
	if TraceHook == nil {
		_, err := w.Write(injectWasmEnvelope(buf.Bytes(), c.wasmName, c.compression, c.compiler, c.multiplexed))
		return err
	}
	start := time.Now()
	injected := injectWasmEnvelope(buf.Bytes(), c.wasmName, c.compression, c.compiler, c.multiplexed)
	traceStage(ctx, TraceEvent{
		Kind:  "injection",
		Name:  c.wasmName,
		MS:    time.Since(start).Milliseconds(),
		Bytes: len(injected),
	})
	_, err := w.Write(injected)
	return err
}

// httpPath is threaded down instead of read from config.Path at request time:
// DefaultConfig is a single shared value reused by every page that declares no
// config of its own, so its Path field holds whatever route registered last.
func (config *RouteConfig[T]) resolveHandler(httpPath string, component func(T) templ.Component) http.HandlerFunc {
	switch config.Type {
	case STATIC:
		store := getGlobalCacheStore()
		cacheType := getGlobalCacheType()
		return config.staticHandler(httpPath, component, store, cacheType)
	case ISR:
		store := getGlobalCacheStore()
		cacheType := getGlobalCacheType()
		return config.isrHandler(httpPath, component, store, cacheType)
	default:
		return config.dynamicHandler(component)
	}
}

func (config *RouteConfig[T]) dynamicHandler(component func(T) templ.Component) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Middleware runs via statusCapture; if it wrote >= 300, abort without rendering.
		var start time.Time
		if TraceHook != nil {
			start = time.Now()
		}
		sc := &statusCapture{ResponseWriter: w}
		middlewareResult := config.Middleware(sc, r)
		if TraceHook != nil {
			traceStage(r.Context(), TraceEvent{
				Kind: "middleware",
				Name: configTypeName(config.Type),
				MS:   time.Since(start).Milliseconds(),
				In:   traceTrunc(r.Method + " " + r.URL.RequestURI()),
				Out:  traceTrunc(fmt.Sprintf("%v", middlewareResult)),
			})
		}
		if sc.Status() >= 300 {
			return // DYNAMIC: no warning, no render, no cache
		}
		config.Render(r, w, component(middlewareResult))
	}
}

// pageCacheControl is the Cache-Control served on static page HTML. The
// default pins a year in the browser: the deploy's edge invalidation handles
// shared caches, and pages are the app's most stable payload. Serving
// profiles whose assets stream from an edge the deploy invalidates (the GCP
// CDN profile) override it at startup: there the page HTML is not
// fingerprinted, so a redeploy must show on a plain reload, and the override
// keeps the edge caching while the browser revalidates.
var pageCacheControl = "max-age=31536000"

// pageCacheKey builds the cache key for a page response. The version prefix
// isolates entries from older key formats, the method keeps different verbs on
// the same path from colliding, and the full RequestURI retains query params.
func pageCacheKey(r *http.Request) string {
	return "page:v2:" + r.Method + ":" + r.URL.RequestURI()
}

// apiCacheKey builds the cache key for an API response using the same method
// and query-string-aware scheme as pageCacheKey.
func apiCacheKey(r *http.Request) string {
	return "api:v2:" + r.Method + ":" + r.URL.RequestURI()
}

func (config *RouteConfig[T]) staticHandler(httpPath string, component func(T) templ.Component, store CacheStore, cacheType CacheType) http.HandlerFunc {
	stageName := configTypeName(config.Type)
	return func(w http.ResponseWriter, r *http.Request) {
		traced := TraceHook != nil
		// CACHE_CONTROL_HEADERS mode: run middleware, then stamp the default
		// header only on success when middleware has not chosen one.
		if cacheType == CACHE_CONTROL_HEADERS {
			var start time.Time
			if traced {
				start = time.Now()
			}
			sc := &statusCapture{ResponseWriter: w}
			middlewareResult := config.Middleware(sc, r)
			if traced {
				traceStage(r.Context(), TraceEvent{
					Kind: "middleware",
					Name: stageName,
					MS:   time.Since(start).Milliseconds(),
					In:   traceTrunc(r.Method + " " + r.URL.RequestURI()),
					Out:  traceTrunc(fmt.Sprintf("%v", middlewareResult)),
				})
			}
			if sc.Status() >= 300 {
				if sc.Status() >= 400 {
					warnStaticAuthRejected(httpPath)
				}
				return
			}
			if w.Header().Get("Cache-Control") == "" {
				w.Header().Set("Cache-Control", pageCacheControl)
			}
			config.Render(r, w, component(middlewareResult))
			return
		}

		// Check cache
		key := pageCacheKey(r)
		if cached, ok := store.Get(key); ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(cached)
			if traced {
				traceStage(r.Context(), TraceEvent{
					Kind:  "render",
					Name:  stageName,
					Cache: "hit",
					Bytes: len(cached),
					Out:   traceTrunc(string(cached)),
				})
			}
			return
		}

		// Cache miss: run middleware via statusCapture; abort on >= 300.
		var start time.Time
		if traced {
			start = time.Now()
		}
		sc := &statusCapture{ResponseWriter: w}
		middlewareResult := config.Middleware(sc, r)
		if traced {
			traceStage(r.Context(), TraceEvent{
				Kind: "middleware",
				Name: stageName,
				MS:   time.Since(start).Milliseconds(),
				In:   traceTrunc(r.Method + " " + r.URL.RequestURI()),
				Out:  traceTrunc(fmt.Sprintf("%v", middlewareResult)),
			})
		}
		if sc.Status() >= 300 {
			if sc.Status() >= 400 {
				warnStaticAuthRejected(httpPath)
			}
			return
		}

		// Render to buffer
		var buf bytes.Buffer
		if err := component(middlewareResult).Render(r.Context(), &buf); err != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			// NOT cached on render error
			return
		}
		store.Set(key, buf.Bytes(), 0)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(buf.Bytes())
		if traced {
			traceStage(r.Context(), TraceEvent{
				Kind:  "render",
				Name:  stageName,
				Cache: "miss",
				Bytes: buf.Len(),
				Out:   traceTrunc(buf.String()),
			})
		}
	}
}

func (config *RouteConfig[T]) isrHandler(httpPath string, component func(T) templ.Component, store CacheStore, cacheType CacheType) http.HandlerFunc {
	stageName := configTypeName(config.Type)
	return func(w http.ResponseWriter, r *http.Request) {
		traced := TraceHook != nil
		// CACHE_CONTROL_HEADERS mode: run middleware, then stamp the default
		// header only on success when middleware has not chosen one.
		if cacheType == CACHE_CONTROL_HEADERS {
			var start time.Time
			if traced {
				start = time.Now()
			}
			sc := &statusCapture{ResponseWriter: w}
			middlewareResult := config.Middleware(sc, r)
			if traced {
				traceStage(r.Context(), TraceEvent{
					Kind: "middleware",
					Name: stageName,
					MS:   time.Since(start).Milliseconds(),
					In:   traceTrunc(r.Method + " " + r.URL.RequestURI()),
					Out:  traceTrunc(fmt.Sprintf("%v", middlewareResult)),
				})
			}
			if sc.Status() >= 300 {
				if sc.Status() >= 400 {
					warnStaticAuthRejected(httpPath)
				}
				return
			}
			if w.Header().Get("Cache-Control") == "" {
				w.Header().Set("Cache-Control", fmt.Sprintf(
					"max-age=%v, stale-while-revalidate=%v, stale-if-error=%v",
					config.RevalidateInSec, config.RevalidateInSec, config.RevalidateInSec,
				))
			}
			config.Render(r, w, component(middlewareResult))
			return
		}

		// Check cache
		key := pageCacheKey(r)
		if cached, ok := store.Get(key); ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(cached)
			if traced {
				traceStage(r.Context(), TraceEvent{
					Kind:  "render",
					Name:  stageName,
					Cache: "hit",
					Bytes: len(cached),
					Out:   traceTrunc(string(cached)),
				})
			}
			return
		}

		// Cache miss: run middleware via statusCapture; abort on >= 300.
		var start time.Time
		if traced {
			start = time.Now()
		}
		sc := &statusCapture{ResponseWriter: w}
		middlewareResult := config.Middleware(sc, r)
		if traced {
			traceStage(r.Context(), TraceEvent{
				Kind: "middleware",
				Name: stageName,
				MS:   time.Since(start).Milliseconds(),
				In:   traceTrunc(r.Method + " " + r.URL.RequestURI()),
				Out:  traceTrunc(fmt.Sprintf("%v", middlewareResult)),
			})
		}
		if sc.Status() >= 300 {
			if sc.Status() >= 400 {
				warnStaticAuthRejected(httpPath)
			}
			return
		}

		// Render to buffer (with TTL for ISR)
		var buf bytes.Buffer
		if err := component(middlewareResult).Render(r.Context(), &buf); err != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			// NOT cached on render error
			return
		}
		ttl := time.Duration(config.RevalidateInSec) * time.Second
		store.Set(key, buf.Bytes(), ttl)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(buf.Bytes())
		if traced {
			traceStage(r.Context(), TraceEvent{
				Kind:  "render",
				Name:  stageName,
				Cache: "miss",
				Bytes: buf.Len(),
				Out:   traceTrunc(buf.String()),
			})
		}
	}
}

func (config *RouteConfig[T]) Render(r *http.Request, w http.ResponseWriter, component templ.Component) error {
	if TraceHook == nil {
		return component.Render(r.Context(), w)
	}
	start := time.Now()
	tw := &traceWriter{ResponseWriter: w}
	err := component.Render(r.Context(), tw)
	traceStage(r.Context(), TraceEvent{
		Kind:  "render",
		Name:  configTypeName(config.Type),
		MS:    time.Since(start).Milliseconds(),
		Bytes: tw.written,
		Out:   traceTrunc(tw.out()),
	})
	return err
}

type ApiRouteConfig struct {
	Type            ConfigType
	HttpMethod      HttpMethod
	RevalidateInSec int
}

func (config *ApiRouteConfig) RegisterRoute(r chi.Router, httpPath string, fn func(w http.ResponseWriter, r *http.Request)) {
	validateRouteConfig("API", config.Type, config.RevalidateInSec, httpPath)
	handler := config.resolveApiHandler(fn, httpPath)

	switch config.HttpMethod {
	case GET:
		r.Get(httpPath, handler)
	case POST:
		r.Post(httpPath, handler)
	case PUT:
		r.Put(httpPath, handler)
	case PATCH:
		r.Patch(httpPath, handler)
	case DELETE:
		r.Delete(httpPath, handler)
	}
}

type cachedAPIResponse struct {
	StatusCode  int
	ContentType string
	Headers     map[string][]string
	Body        []byte
}

// unshareableAPIResponseHeaders lists headers that must not be stored in the
// shared cache or replayed to another client: hop-by-hop headers, per-client
// cookies, the origin-generated Date, and the body-length header.
var unshareableAPIResponseHeaders = map[string]struct{}{
	"Connection":          {},
	"Proxy-Connection":    {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
	"Set-Cookie":          {},
	"Date":                {},
	"Content-Length":      {},
}

// captureAPIResponseHeaders copies the shareable response headers for caching.
// Headers named in Connection are treated as hop-by-hop as well.
func captureAPIResponseHeaders(h http.Header) map[string][]string {
	if len(h) == 0 {
		return nil
	}

	connectionNames := make(map[string]struct{})
	for _, value := range h.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if name := http.CanonicalHeaderKey(strings.TrimSpace(token)); name != "" {
				connectionNames[name] = struct{}{}
			}
		}
	}

	headers := make(map[string][]string, len(h))
	for name, values := range h {
		canonical := http.CanonicalHeaderKey(name)
		if _, skip := unshareableAPIResponseHeaders[canonical]; skip {
			continue
		}
		if _, skip := connectionNames[canonical]; skip {
			continue
		}
		headers[canonical] = append(headers[canonical], values...)
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

func encodeCachedAPIResponse(resp cachedAPIResponse) ([]byte, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(resp); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeCachedAPIResponse(data []byte) (cachedAPIResponse, error) {
	var resp cachedAPIResponse
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&resp); err != nil {
		return resp, err
	}
	return resp, nil
}

func replayAPIResponse(w http.ResponseWriter, resp cachedAPIResponse) {
	for name, values := range resp.Headers {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	if resp.ContentType != "" && w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", resp.ContentType)
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(resp.Body)
}

func (config *ApiRouteConfig) resolveApiHandler(fn func(http.ResponseWriter, *http.Request), httpPath string) http.HandlerFunc {
	switch config.Type {
	case STATIC:
		store := getGlobalCacheStore()
		cacheType := getGlobalCacheType()
		return config.apiStaticHandler(fn, httpPath, store, cacheType)
	case ISR:
		store := getGlobalCacheStore()
		cacheType := getGlobalCacheType()
		return config.apiISRHandler(fn, httpPath, store, cacheType)
	default:
		if TraceHook == nil {
			return fn
		}
		// DYNAMIC APIs run bare otherwise, so wrap only for the trace: around
		// the handler we capture handler time, input payload, and output size.
		return func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			in := traceCaptureRequest(r)
			tw := &traceWriter{ResponseWriter: w}
			fn(tw, r)
			traceStage(r.Context(), TraceEvent{
				Kind:  "api",
				Name:  configTypeName(config.Type),
				MS:    time.Since(start).Milliseconds(),
				Bytes: tw.written,
				In:    in,
				Out:   traceTrunc(tw.out()),
			})
		}
	}
}

// serveAPIWithCacheControlHeaders runs an API handler through a writer that
// stamps the framework Cache-Control default only on successful responses and
// preserves any Cache-Control the handler set itself.
func (config *ApiRouteConfig) serveAPIWithCacheControlHeaders(w http.ResponseWriter, r *http.Request, cacheControl string, fn func(http.ResponseWriter, *http.Request)) {
	cw := newCacheControlResponseWriter(w, cacheControl)
	if TraceHook != nil {
		start := time.Now()
		in := traceCaptureRequest(r)
		tw := &traceWriter{ResponseWriter: cw}
		fn(tw, r)
		cw.finish()
		traceStage(r.Context(), TraceEvent{
			Kind:  "api",
			Name:  configTypeName(config.Type),
			MS:    time.Since(start).Milliseconds(),
			Bytes: tw.written,
			In:    in,
			Out:   traceTrunc(tw.out()),
		})
		return
	}
	fn(cw, r)
	cw.finish()
}

func (config *ApiRouteConfig) apiStaticHandler(fn func(http.ResponseWriter, *http.Request), httpPath string, store CacheStore, cacheType CacheType) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cacheType == CACHE_CONTROL_HEADERS {
			config.serveAPIWithCacheControlHeaders(w, r, "max-age=31536000", fn)
			return
		}

		key := apiCacheKey(r)
		if cached, ok := store.Get(key); ok {
			resp, err := decodeCachedAPIResponse(cached)
			if err == nil {
				replayAPIResponse(w, resp)
				if TraceHook != nil {
					traceStage(r.Context(), TraceEvent{
						Kind:  "api",
						Name:  configTypeName(config.Type),
						Cache: "hit",
						Bytes: len(resp.Body),
						Out:   traceTrunc(string(resp.Body)),
					})
				}
				return
			}
		}

		rec := httptest.NewRecorder()
		var in string
		if TraceHook != nil {
			in = traceCaptureRequest(r)
		}
		fn(rec, r)

		resp := cachedAPIResponse{
			StatusCode:  rec.Code,
			ContentType: rec.Header().Get("Content-Type"),
			Headers:     captureAPIResponseHeaders(rec.Header()),
			Body:        rec.Body.Bytes(),
		}
		// Cache only when status < 500: 5xx is transient, 4xx stays cacheable.
		if resp.StatusCode < 500 {
			if encoded, err := encodeCachedAPIResponse(resp); err == nil {
				store.Set(key, encoded, 0)
			}
		}
		replayAPIResponse(w, resp)
		if TraceHook != nil {
			traceStage(r.Context(), TraceEvent{
				Kind:  "api",
				Name:  configTypeName(config.Type),
				Cache: "miss",
				Bytes: len(resp.Body),
				In:    in,
				Out:   traceTrunc(string(resp.Body)),
			})
		}
	}
}

func (config *ApiRouteConfig) apiISRHandler(fn func(http.ResponseWriter, *http.Request), httpPath string, store CacheStore, cacheType CacheType) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cacheType == CACHE_CONTROL_HEADERS {
			cacheControl := fmt.Sprintf(
				"max-age=%v, stale-while-revalidate=%v, stale-if-error=%v",
				config.RevalidateInSec, config.RevalidateInSec, config.RevalidateInSec,
			)
			config.serveAPIWithCacheControlHeaders(w, r, cacheControl, fn)
			return
		}

		key := apiCacheKey(r)
		if cached, ok := store.Get(key); ok {
			resp, err := decodeCachedAPIResponse(cached)
			if err == nil {
				replayAPIResponse(w, resp)
				if TraceHook != nil {
					traceStage(r.Context(), TraceEvent{
						Kind:  "api",
						Name:  configTypeName(config.Type),
						Cache: "hit",
						Bytes: len(resp.Body),
						Out:   traceTrunc(string(resp.Body)),
					})
				}
				return
			}
		}

		rec := httptest.NewRecorder()
		var in string
		if TraceHook != nil {
			in = traceCaptureRequest(r)
		}
		fn(rec, r)

		ttl := time.Duration(config.RevalidateInSec) * time.Second
		resp := cachedAPIResponse{
			StatusCode:  rec.Code,
			ContentType: rec.Header().Get("Content-Type"),
			Headers:     captureAPIResponseHeaders(rec.Header()),
			Body:        rec.Body.Bytes(),
		}
		// Cache only when status < 500: 5xx is transient, 4xx stays cacheable.
		if resp.StatusCode < 500 {
			if encoded, err := encodeCachedAPIResponse(resp); err == nil {
				store.Set(key, encoded, ttl)
			}
		}
		replayAPIResponse(w, resp)
		if TraceHook != nil {
			traceStage(r.Context(), TraceEvent{
				Kind:  "api",
				Name:  configTypeName(config.Type),
				Cache: "miss",
				Bytes: len(resp.Body),
				In:    in,
				Out:   traceTrunc(string(resp.Body)),
			})
		}
	}
}

type RouteTemplate struct {
	FunctionName      string
	ConfigName        string
	PackageName       string
	ConfigPackageName string
	HttpPath          string
	QuotedHttpPath    string
	OriginFile        string
}

type Imports struct {
	Package     string
	PackagePath string
}

type TemplateInfo struct {
	GoModName     string
	ImportDefault bool
	Imports       []Imports
	Routes        []RouteTemplate
	ApiRoutes     []RouteTemplate
}

type FileBasedRouteHelper struct {
	TemplateInfo          TemplateInfo
	OutputFile            string
	TemplateFile          string
	ApiRoutesFolder       string
	ComponentRoutesFolder string
	PageRoutesFolder      string
	Template              helpers.TemplateHelper
}

func NewFileBasedRouteHelper() FileBasedRouteHelper {
	return FileBasedRouteHelper{
		OutputFile:            "./src/routes/routes_gen.go",
		TemplateFile:          routesGenTemplatePath,
		ApiRoutesFolder:       "./src/api",
		ComponentRoutesFolder: "./src/components",
		PageRoutesFolder:      "./src/pages",
		Template:              helpers.NewTemplateHelper(),
	}
}

func (helper *FileBasedRouteHelper) Render(goModName string) error {
	helper.Initialize(goModName)
	// 1️⃣ Walk through ./src/pages
	if err := helper.collectPageInfo(goModName); err != nil {
		return err
	}
	// 2️⃣ Walk through ./src/components
	if err := helper.collectComponentsInfo(goModName); err != nil {
		return err
	}
	// 3️⃣ Walk through ./src/api
	if err := helper.collectApiRoutesInfo(goModName); err != nil {
		return err
	}
	// 4️⃣ Deduplicate imports
	helper.RemoveDuplicates()
	helper.pruneMissingFiles()

	// 5️⃣ Render, and write only when the bytes change. This file is committed in
	// the user's project and read by the Go build; rewriting it on every cycle
	// churns its mtime and, before the import sort above, its contents too.
	rendered, err := helper.Template.RenderToString(routesGenTemplateFS, helper.TemplateFile, helper.TemplateInfo)
	if err != nil {
		return err
	}
	if existing, readErr := os.ReadFile(helper.OutputFile); readErr == nil && string(existing) == rendered {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(helper.OutputFile), 0755); err != nil {
		return err
	}
	return os.WriteFile(helper.OutputFile, []byte(rendered), 0644)
}

func (helper *FileBasedRouteHelper) collectApiRoutesInfo(goModName string) error {
	err := filepath.Walk(helper.ApiRoutesFolder, func(path string, info os.FileInfo, err error) error {
		var route RouteTemplate
		if err != nil {
			return err
		}
		if strings.HasSuffix(info.Name(), ".go") {
			route.OriginFile = path
			route.ConfigName = "DefaultApiConfig"
			route.ConfigPackageName = "routes"

			scan, scanErr := astScanFile(path)
			if scanErr != nil {
				// Mid-edit / malformed source: skip silently, matching prior regex behavior.
				return nil
			}

			if scan.PackageName != "" {
				route.PackageName = scan.PackageName
				route.ConfigPackageName = scan.PackageName
				relPath, err := filepath.Rel("src", filepath.Dir(path))
				if err != nil {
					return fmt.Errorf("failed to get relative import path for %s: %w", path, err)
				}
				importStruct := Imports{
					Package:     route.PackageName,
					PackagePath: fmt.Sprintf("%s/src/%s", goModName, filepath.ToSlash(relPath)),
				}
				helper.TemplateInfo.Imports = append(helper.TemplateInfo.Imports, importStruct)
			}

			if scan.ApiRouteConfigName != "" {
				route.ConfigName = scan.ApiRouteConfigName
			} else {
				route.ConfigName = "DefaultApiConfig"
				route.ConfigPackageName = "routes"
			}

			if scan.ApiFuncName != "" {
				route.FunctionName = scan.ApiFuncName
			}

			route.HttpPath = helper.normalizeHttpPath(path)
			route.QuotedHttpPath = strconv.Quote(route.HttpPath)
			if route.FunctionName != "" {
				helper.TemplateInfo.ApiRoutes = append(helper.TemplateInfo.ApiRoutes, route)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to walk through api: %w", err)
	}
	return nil
}

func (helper *FileBasedRouteHelper) collectComponentsInfo(goModName string) error {
	err := filepath.Walk(helper.ComponentRoutesFolder, func(path string, info os.FileInfo, err error) error {
		var route RouteTemplate
		if err != nil {
			return err
		}
		if strings.HasSuffix(info.Name(), "templ.go") {
			route.OriginFile = path
			route.ConfigName = "DefaultConfig"
			route.ConfigPackageName = "routes"

			scan, scanErr := astScanFile(path)
			if scanErr != nil {
				return nil
			}

			if scan.PackageName != "" {
				route.PackageName = scan.PackageName
				route.ConfigPackageName = scan.PackageName
				relPath, err := filepath.Rel("src", filepath.Dir(path))
				if err != nil {
					return fmt.Errorf("failed to get relative import path for %s: %w", path, err)
				}
				importStruct := Imports{
					Package:     route.PackageName,
					PackagePath: fmt.Sprintf("%s/src/%s", goModName, filepath.ToSlash(relPath)),
				}
				helper.TemplateInfo.Imports = append(helper.TemplateInfo.Imports, importStruct)
			}

			if scan.RouteConfigName != "" {
				route.ConfigName = scan.RouteConfigName
			} else {
				route.ConfigName = "DefaultConfig"
				route.ConfigPackageName = "routes"
			}

			if scan.RouteFuncName != "" {
				route.FunctionName = scan.RouteFuncName
			}

			route.HttpPath = helper.normalizeHttpPath(path)
			route.QuotedHttpPath = strconv.Quote(route.HttpPath)
			if route.FunctionName != "" {
				helper.TemplateInfo.Routes = append(helper.TemplateInfo.Routes, route)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to walk through components: %w", err)
	}
	return nil
}

func (helper *FileBasedRouteHelper) collectPageInfo(goModName string) error {
	err := filepath.Walk(helper.PageRoutesFolder, func(path string, info os.FileInfo, err error) error {
		var route RouteTemplate
		if err != nil {
			return err
		}
		if strings.HasSuffix(info.Name(), "templ.go") {
			route.OriginFile = path
			route.ConfigName = "DefaultConfig"
			route.ConfigPackageName = "routes"

			scan, scanErr := astScanFile(path)
			if scanErr != nil {
				return nil
			}

			if scan.PackageName != "" {
				route.PackageName = scan.PackageName
				route.ConfigPackageName = scan.PackageName
				relPath, err := filepath.Rel("src", filepath.Dir(path))
				if err != nil {
					return fmt.Errorf("failed to get relative import path for %s: %w", path, err)
				}
				importStruct := Imports{
					Package:     route.PackageName,
					PackagePath: fmt.Sprintf("%s/src/%s", goModName, filepath.ToSlash(relPath)),
				}
				helper.TemplateInfo.Imports = append(helper.TemplateInfo.Imports, importStruct)
			}

			if scan.RouteConfigName != "" {
				route.ConfigName = scan.RouteConfigName
			} else {
				route.ConfigName = "DefaultConfig"
				route.ConfigPackageName = "routes"
			}

			if scan.RouteFuncName != "" {
				route.FunctionName = scan.RouteFuncName
			}

			route.HttpPath = helper.normalizeHttpPath(path)
			route.QuotedHttpPath = strconv.Quote(route.HttpPath)
			if route.FunctionName != "" {
				helper.TemplateInfo.Routes = append(helper.TemplateInfo.Routes, route)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to walk through pages: %w", err)
	}
	return nil
}

func (helper *FileBasedRouteHelper) pruneMissingFiles() {
	validFiles := make(map[string]bool)

	// Check existence based on OriginFile
	for _, route := range append(helper.TemplateInfo.Routes, helper.TemplateInfo.ApiRoutes...) {
		if _, err := os.Stat(route.OriginFile); err == nil {
			validFiles[route.OriginFile] = true
		}
	}

	filteredRoutes := make([]RouteTemplate, 0, len(helper.TemplateInfo.Routes))
	for _, route := range helper.TemplateInfo.Routes {
		if validFiles[route.OriginFile] {
			filteredRoutes = append(filteredRoutes, route)
		}
	}
	helper.TemplateInfo.Routes = filteredRoutes

	filteredApiRoutes := make([]RouteTemplate, 0, len(helper.TemplateInfo.ApiRoutes))
	for _, route := range helper.TemplateInfo.ApiRoutes {
		if validFiles[route.OriginFile] {
			filteredApiRoutes = append(filteredApiRoutes, route)
		}
	}
	helper.TemplateInfo.ApiRoutes = filteredApiRoutes

	// Filter imports based on usage in valid routes
	usedPackages := make(map[string]bool)
	for _, route := range helper.TemplateInfo.Routes {
		usedPackages[route.PackageName] = true
	}
	for _, route := range helper.TemplateInfo.ApiRoutes {
		usedPackages[route.PackageName] = true
	}

	filteredImports := make([]Imports, 0, len(helper.TemplateInfo.Imports))
	for _, imp := range helper.TemplateInfo.Imports {
		if usedPackages[imp.Package] {
			filteredImports = append(filteredImports, imp)
		}
	}
	helper.TemplateInfo.Imports = filteredImports
}

func (helper *FileBasedRouteHelper) normalizeHttpPath(path string) string {
	// Normalize Windows path separators to Unix-style
	if runtime.GOOS == "windows" {
		path = strings.ReplaceAll(path, `\`, `/`)
	}

	// Remove extensions
	path = strings.TrimSuffix(path, "_templ.go")
	path = strings.TrimSuffix(path, ".go")

	// Determine if it's a route that needs var_ to {param} conversion
	isHttpRoute := strings.Contains(path, "src/pages") || strings.Contains(path, "src/components") || strings.Contains(path, "src/api")

	// Remove base prefixes
	path = strings.TrimPrefix(path, "src/pages")
	path = strings.TrimPrefix(path, "src")

	// Normalize /index
	if strings.HasSuffix(path, "/index") {
		path = strings.TrimSuffix(path, "/index")
		if path == "" {
			path = "/"
		}
	}

	// Convert var_param__ to {param} ONLY for HTTP routes
	if isHttpRoute {
		re := regexp.MustCompile(`\bvar_([a-zA-Z_][a-zA-Z0-9_]*)\b`)
		path = re.ReplaceAllString(path, `{$1}`)
	}

	return path
}

func (helper *FileBasedRouteHelper) RemoveDuplicates() {
	for _, route := range helper.TemplateInfo.Routes {
		if route.ConfigName == "DefaultConfig" {
			helper.TemplateInfo.ImportDefault = true
		}
	}
	for _, route := range helper.TemplateInfo.ApiRoutes {
		if route.ConfigName == "DefaultApiConfig" {
			helper.TemplateInfo.ImportDefault = true
		}
	}
	uniqueImports := make(map[string]Imports)
	for _, imp := range helper.TemplateInfo.Imports {
		uniqueImports[imp.PackagePath] = imp
	}

	helper.TemplateInfo.Imports = make([]Imports, 0, len(uniqueImports))
	for _, imp := range uniqueImports {
		helper.TemplateInfo.Imports = append(helper.TemplateInfo.Imports, imp)
	}
	// Sort by import path. Ranging a map yields a different order on every run,
	// which reshuffled the import block of the generated file each build: the
	// file is committed in a user's project, so every build produced a diff.
	sort.Slice(helper.TemplateInfo.Imports, func(i, j int) bool {
		return helper.TemplateInfo.Imports[i].PackagePath < helper.TemplateInfo.Imports[j].PackagePath
	})
}

func (helper *FileBasedRouteHelper) Initialize(goModName string) {
	helper.TemplateInfo.ApiRoutes = []RouteTemplate{}
	helper.TemplateInfo.Routes = []RouteTemplate{}
	helper.TemplateInfo.GoModName = goModName
	helper.TemplateInfo.ImportDefault = false
}
