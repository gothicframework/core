//go:build js && wasm

package runtime

import (
	"errors"
	"sync"
	"syscall/js"
)

// ErrFetchCancelled is the sentinel error carried in FetchResult.Err when a
// cancellable Fetch request is cancelled by an explicit Cancel call, a
// cancelled context, the calling component scope unmounting, or the whole
// instance halting. Compare with errors.Is(r.Err, ErrFetchCancelled).
//
// Cancellation acknowledges local abort and cleanup (the fetch AbortController
// was aborted, callbacks were released, and the terminal result is on its way).
// It does not prove the remote server stopped processing or that the TCP socket
// closed.
var ErrFetchCancelled = errors.New("gothic: fetch cancelled")

// ErrFetchTimeout is the sentinel error carried in FetchResult.Err when a
// context deadline expires before the request completes. Compare with
// errors.Is(r.Err, ErrFetchTimeout).
var ErrFetchTimeout = errors.New("gothic: fetch timeout")

// FetchContextSignal is the minimal cancellation surface accepted by
// FetchContext and FetchChanContext. A standard context.Context (including
// context.WithCancel and context.WithTimeout values) satisfies it directly.
// The runtime declares this narrow interface instead of importing the context
// package: every component binary carries the runtime, and linking context
// (which imports time) would add ~5 KB to components that never use it.
type FetchContextSignal interface {
	Done() <-chan struct{}
	Err() error
}

// FetchHandle is the handle returned by FetchCancelable. Result yields exactly
// one terminal FetchResult — the normal response, an ordinary transport error,
// ErrFetchCancelled, or ErrFetchTimeout. Cancel requests cancellation of the
// in-flight request and is safe to call from any goroutine, more than once, and
// after the request has already completed (a no-op then).
type FetchHandle struct {
	Result <-chan FetchResult
	req    *fetchRequest
}

// Cancel requests cancellation of the in-flight request. It is idempotent and
// nil-safe; calling it on a completed request does nothing. The request's
// AbortController is aborted and exactly one FetchResult with Err set to
// ErrFetchCancelled is delivered on Result.
func (h *FetchHandle) Cancel() {
	if h == nil || h.req == nil {
		return
	}
	h.req.cancel(ErrFetchCancelled)
}

// FetchCancelable starts a cancellable HTTP request and returns a handle whose
// Result channel yields exactly one terminal FetchResult. It does not block.
//
// Unlike FetchChan, a cancellable request also delivers a terminal result when
// the calling component scope unmounts (ErrFetchCancelled) or the whole Go
// instance halts — delivery does not depend on scoped promise reactions that
// the runtime suppresses after unmount. The request is still aborted
// automatically on teardown; Cancel lets the caller request cancellation and
// observe the acknowledgment itself.
//
// Example:
//
//	h := FetchCancelable("/api/slow", FetchConfig{Method: "GET"})
//	h.Cancel() // idempotent, safe from any goroutine/callback
//	res := <-h.Result
//	if errors.Is(res.Err, ErrFetchCancelled) {
//		// local abort completed; safe to join the worker
//	}
//
// Prefer FetchChanContext/FetchContext when the cancellation source is a
// context.Context.
func FetchCancelable(url string, cfg ...FetchConfig) *FetchHandle {
	var c FetchConfig
	if len(cfg) > 0 {
		c = cfg[0]
	}
	req := startFetchRequest(nil, url, c, nil)
	return &FetchHandle{Result: req.ch, req: req}
}

// FetchAsyncContext is the context-aware callback form of Fetch: it starts a
// cancellable request without blocking and invokes done(Response, err) exactly
// once for success, transport failure, explicit cancellation, or context
// cancellation/deadline. If the calling component scope unmounts (or the whole
// instance halts) before the request completes, the request is still aborted and
// cleaned up and done is NOT invoked — the same no-callback-after-teardown rule
// as FetchAsync. Use FetchAsyncCancelable (handle.Result) or FetchChanContext
// when you need to observe the terminal cancellation result after teardown.
func FetchAsyncContext(ctx FetchContextSignal, url string, cfg FetchConfig, done func(Response, error)) {
	var d func(FetchResult)
	if done != nil {
		d = func(res FetchResult) { done(res.Response, res.Err) }
	}
	startFetchRequest(ctx, url, cfg, d)
}

// FetchAsyncCancelable starts a cancellable request in callback form and
// returns its handle. done runs once in the calling scope like FetchAsync, and
// the handle's Cancel()/Result work exactly like FetchCancelable. If the scope
// unmounts first, done is suppressed (no user callback after teardown) while
// Result still yields ErrFetchCancelled so a worker can join on the handle.
func FetchAsyncCancelable(url string, cfg FetchConfig, done func(Response, error)) *FetchHandle {
	var d func(FetchResult)
	if done != nil {
		d = func(res FetchResult) { done(res.Response, res.Err) }
	}
	req := startFetchRequest(nil, url, cfg, d)
	return &FetchHandle{Result: req.ch, req: req}
}

// FetchChanContext is the context-aware channel form: it starts a cancellable
// HTTP request and returns a receive-only channel that yields exactly one
// terminal FetchResult. Cancelling ctx (or its deadline expiring) aborts the
// request and delivers ErrFetchCancelled (or ErrFetchTimeout for a deadline).
// It does not block.
//
// The result channel is buffered (cap 1) so delivery never blocks. Scope
// teardown and whole-instance halt also deliver a terminal cancellation result.
func FetchChanContext(ctx FetchContextSignal, url string, cfg ...FetchConfig) <-chan FetchResult {
	var c FetchConfig
	if len(cfg) > 0 {
		c = cfg[0]
	}
	return startFetchRequest(ctx, url, c, nil).ch
}

// FetchContext is the blocking, context-aware form of Fetch. It blocks until
// the request completes or ctx is cancelled/times out, or the calling scope
// unmounts, or the instance halts. On cancellation it returns ErrFetchCancelled
// (or ErrFetchTimeout when ctx's deadline expired); on ordinary transport
// failure it returns the transport error as before.
//
// As with Fetch, call it from a goroutine or event handler and keep the
// blocking receive outside RunInScope; parkScope is applied around the receive.
func FetchContext(ctx FetchContextSignal, url string, cfg ...FetchConfig) (Response, error) {
	var c FetchConfig
	if len(cfg) > 0 {
		c = cfg[0]
	}
	req := startFetchRequest(ctx, url, c, nil)
	restore := parkScope()
	res := <-req.ch
	restore()
	return res.Response, res.Err
}

// ── request state machine ──────────────────────────────────────────────────

// fetchRequest owns one cancellable fetch from dispatch through exactly one
// terminal transition. Every path (success, transport error, explicit cancel,
// context cancel/deadline, scope unmount, instance halt) goes through complete,
// which marks the request terminal, closes its per-request promise token,
// releases pending callback pairs and the scope hook, aborts the controller
// when cancelled, and delivers exactly one FetchResult on ch.
type fetchRequest struct {
	mu       sync.Mutex
	done     bool
	token    js.Value // per-request {__unmounted} object passed to __gothicScopedThen
	ch       chan FetchResult
	finished chan struct{}
	scope    string
	hook     func()
	pending  func()
	ac       js.Value
	onDone   func(FetchResult)
}

var (
	fetchHaltHook    func()
	activeFetchesMu  sync.Mutex
	activeFetches    []*fetchRequest
	activeFetchesOff bool
)

func trackFetch(r *fetchRequest) bool {
	activeFetchesMu.Lock()
	defer activeFetchesMu.Unlock()
	if activeFetchesOff {
		return false
	}
	// Install the halt backstop lazily so the rest of the cancellable-fetch
	// machinery stays out of component binaries that never call it.
	if fetchHaltHook == nil {
		fetchHaltHook = cancelActiveFetchesOnHalt
	}
	activeFetches = append(activeFetches, r)
	return true
}

func untrackFetch(r *fetchRequest) {
	activeFetchesMu.Lock()
	defer activeFetchesMu.Unlock()
	for i, p := range activeFetches {
		if p == r {
			last := len(activeFetches) - 1
			activeFetches[i] = activeFetches[last]
			activeFetches[last] = nil
			activeFetches = activeFetches[:last]
			return
		}
	}
}

// cancelActiveFetchesOnHalt settles every pending cancellable request when the
// whole Go instance halts (GothicHaltChan closes). Scope teardown hooks
// normally run first and settle their own requests; this is the backstop for
// whole-instance halt.
func cancelActiveFetchesOnHalt() {
	activeFetchesMu.Lock()
	activeFetchesOff = true
	list := append([]*fetchRequest(nil), activeFetches...)
	activeFetchesMu.Unlock()
	for _, r := range list {
		r.cancelSilent(ErrFetchCancelled)
	}
}

func startFetchRequest(sig FetchContextSignal, url string, cfg FetchConfig, onDone func(FetchResult)) *fetchRequest {
	scope := CaptureScope()
	req := newFetchRequest(scope, onDone)

	if sig != nil {
		if err := sig.Err(); err != nil {
			req.cancel(contextFetchError(sig, err))
			return req
		}
		if done := sig.Done(); done != nil {
			go func() {
				select {
				case <-done:
					req.cancel(contextFetchError(sig, sig.Err()))
				case <-req.finished:
				}
			}()
		}
	}
	req.start(url, cfg)
	return req
}

// contextFetchError classifies a cancelled context. Standard context deadlines
// report DeadlineExceeded whose Error() is this stable string; checking it avoids
// importing context just to compare the sentinel.
func contextFetchError(sig FetchContextSignal, err error) error {
	if err == nil && sig != nil {
		err = sig.Err()
	}
	if err != nil && err.Error() == "context deadline exceeded" {
		return ErrFetchTimeout
	}
	return ErrFetchCancelled
}

func newFetchRequest(scope string, onDone func(FetchResult)) *fetchRequest {
	req := &fetchRequest{
		ch:       make(chan FetchResult, 1),
		finished: make(chan struct{}),
		scope:    scope,
		onDone:   onDone,
	}
	token := js.Global().Get("Object").New()
	token.Set("__unmounted", false)
	req.token = token

	if !trackFetch(req) {
		// The instance has already halted; settle immediately and issue no
		// network request.
		req.finish(FetchResult{Err: ErrFetchCancelled}, false, false)
		return req
	}

	// Register the scope unmount hook synchronously under the caller's scope.
	// The hook delivers the terminal cancellation directly from teardown; it
	// does not depend on scoped promise reactions.
	runInScope(scope, func() {
		req.hook = OnUnmount(func() { req.cancelSilent(ErrFetchCancelled) })
	})
	return req
}

func (r *fetchRequest) start(url string, cfg FetchConfig) {
	if r.isDone() {
		return
	}
	sc := r.scope
	withBodyHashFetch(url, &cfg, r, func() {
		runInScope(sc, func() { r.dispatch(url, cfg) })
	})
}

func (r *fetchRequest) isDone() bool {
	r.mu.Lock()
	done := r.done
	r.mu.Unlock()
	return done
}

func (r *fetchRequest) attachPending(release func()) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return false
	}
	r.pending = release
	return true
}

// releasePendingPair takes and releases the currently attached promise pair.
// Callers use it when their callback fires or when the request terminates.
func (r *fetchRequest) releasePendingPair() {
	r.mu.Lock()
	release := r.pending
	r.pending = nil
	r.mu.Unlock()
	if release != nil {
		release()
	}
}

func (r *fetchRequest) setController(ac js.Value) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return false
	}
	r.ac = ac
	return true
}

// cancel requests cancellation with the given sentinel error. It is
// idempotent and safe to call after any terminal transition.
func (r *fetchRequest) cancel(err error) {
	if err == nil {
		err = ErrFetchCancelled
	}
	r.finish(FetchResult{Err: err}, true, true)
}

// cancelSilent settles a cancellation triggered by scope teardown or instance
// halt: the request aborts and delivers its terminal result on the channel/handle,
// but the optional callback variant suppresses done (no user callback after
// teardown).
func (r *fetchRequest) cancelSilent(err error) {
	if err == nil {
		err = ErrFetchCancelled
	}
	r.finish(FetchResult{Err: err}, true, false)
}

// finish performs the single terminal transition. It returns true only for the
// caller that won the transition; every other call is a no-op.
func (r *fetchRequest) finish(res FetchResult, abort, notify bool) bool {
	r.mu.Lock()
	if r.done {
		r.mu.Unlock()
		return false
	}
	r.done = true
	token := r.token
	r.token = js.Undefined()
	ac := r.ac
	r.ac = js.Undefined()
	hook := r.hook
	r.hook = nil
	release := r.pending
	r.pending = nil
	onDone := r.onDone
	r.onDone = nil
	scope := r.scope
	r.mu.Unlock()

	// Close the per-request reaction token BEFORE releasing any js.Func pair:
	// __gothicScopedThen checks token.__unmounted before invoking a callback,
	// so a late promise rejection/settlement can never call a released func.
	if token.Truthy() {
		token.Set("__unmounted", true)
	}
	if release != nil {
		release()
	}
	if abort && ac.Truthy() && !ac.IsNull() && !ac.IsUndefined() {
		safeFetchCall(ac, "abort")
	}
	if hook != nil {
		hook()
	}
	untrackFetch(r)
	close(r.finished)
	select {
	case r.ch <- res:
	default:
	}
	if notify && onDone != nil {
		runInScope(scope, func() { onDone(res) })
	}
	return true
}

func (r *fetchRequest) dispatch(url string, cfg FetchConfig) {
	if r.isDone() {
		return
	}
	u, init := buildFetchURLAndInit(url, cfg)
	ac := js.Global().Get("AbortController").New()
	init.Set("signal", ac.Get("signal"))
	if !r.setController(ac) {
		return
	}
	promise, ok, msg := safeFetchCall(js.Global(), "fetch", u, init)
	if !ok {
		r.finish(FetchResult{Err: errors.New(msg)}, false, true)
		return
	}
	r.wireFetchPromise(promise)
}

func (r *fetchRequest) wireFetchPromise(promise js.Value) {
	var thenFn, catchFn js.Func
	release := func() { thenFn.Release(); catchFn.Release() }

	catchFn = js.FuncOf(func(this js.Value, args []js.Value) any {
		r.releasePendingPair()
		if r.isDone() {
			return nil
		}
		msg := "fetch failed"
		if len(args) > 0 {
			msg = fetchErrorMessage(args[0], msg)
		}
		r.finish(FetchResult{Err: errors.New(msg)}, false, true)
		return nil
	})
	thenFn = js.FuncOf(func(this js.Value, args []js.Value) any {
		r.releasePendingPair()
		if r.isDone() {
			return nil
		}
		if len(args) == 0 {
			r.finish(FetchResult{Err: errors.New("gothic: fetch returned no response")}, false, true)
			return nil
		}
		resp := args[0]
		status := resp.Get("status").Int()
		headers := map[string]string{}
		hdrs := resp.Get("headers")
		if !hdrs.IsUndefined() && !hdrs.IsNull() {
			var forEachCb js.Func
			forEachCb = js.FuncOf(func(_ js.Value, a []js.Value) any {
				if len(a) >= 2 {
					headers[a[1].String()] = a[0].String()
				}
				return nil
			})
			hdrs.Call("forEach", forEachCb)
			forEachCb.Release()
		}

		// Read the body via arrayBuffer() (never text()) so binary payloads are
		// preserved byte-for-byte; same contract as Fetch.
		bodyPromise, ok, msg := safeFetchCall(resp, "arrayBuffer")
		if !ok {
			r.finish(FetchResult{Err: errors.New(msg)}, false, true)
			return nil
		}
		r.wireBodyPromise(bodyPromise, status, headers)
		return nil
	})

	if !r.attachPending(release) {
		release()
		return
	}
	js.Global().Call("__gothicScopedThen", r.token, promise, thenFn, catchFn)
}

func (r *fetchRequest) wireBodyPromise(promise js.Value, status int, headers map[string]string) {
	var bufThen, bufCatch js.Func
	release := func() { bufThen.Release(); bufCatch.Release() }

	bufCatch = js.FuncOf(func(_ js.Value, args []js.Value) any {
		r.releasePendingPair()
		if r.isDone() {
			return nil
		}
		msg := "fetch body failed"
		if len(args) > 0 {
			msg = fetchErrorMessage(args[0], msg)
		}
		r.finish(FetchResult{Err: errors.New(msg)}, false, true)
		return nil
	})
	bufThen = js.FuncOf(func(_ js.Value, args []js.Value) any {
		r.releasePendingPair()
		if r.isDone() {
			return nil
		}
		if len(args) == 0 {
			r.finish(FetchResult{Err: errors.New("gothic: fetch returned no body")}, false, true)
			return nil
		}
		uint8Array := js.Global().Get("Uint8Array").New(args[0])
		data := make([]byte, uint8Array.Get("length").Int())
		js.CopyBytesToGo(data, uint8Array)
		r.finish(FetchResult{Response: Response{Status: status, Headers: headers, Body: data}}, false, true)
		return nil
	})

	if !r.attachPending(release) {
		release()
		return
	}
	js.Global().Call("__gothicScopedThen", r.token, promise, bufThen, bufCatch)
}

// withBodyHashFetch is the cancellable twin of withBodyHash: the digest pair
// shares the request's lifetime, token and pending-pair slot, so cancellation
// before dispatch closes the token, releases the pair, and suppresses the
// continuation (no fetch is ever issued for the cancelled request).
func withBodyHashFetch(url string, cfg *FetchConfig, r *fetchRequest, next func()) {
	if r.isDone() {
		return
	}
	if !shouldSignFetch(providerIsAWS(), sameOriginURL(url, pageOrigin())) {
		next()
		return
	}
	if _, ok := cfg.Headers[contentSha256Header]; ok {
		next()
		return
	}
	body := fetchBodyBytes(cfg.Body, cfg.BodyBytes)
	if len(body) == 0 {
		setFetchHeader(cfg, contentSha256Header, emptyBodyHash)
		next()
		return
	}
	subtle := js.Global().Get("crypto")
	if subtle.Truthy() {
		subtle = subtle.Get("subtle")
	}
	if !subtle.Truthy() {
		ConsoleLog("gothic: crypto.subtle unavailable, sending", url, "unsigned")
		next()
		return
	}
	buf := js.Global().Get("Uint8Array").New(len(body))
	js.CopyBytesToJS(buf, body)

	var onOK, onErr js.Func
	release := func() { onOK.Release(); onErr.Release() }
	onOK = js.FuncOf(func(this js.Value, args []js.Value) any {
		r.releasePendingPair()
		if r.isDone() {
			return nil
		}
		if len(args) > 0 {
			setFetchHeader(cfg, contentSha256Header, hexOfDigest(args[0]))
		}
		next()
		return nil
	})
	onErr = js.FuncOf(func(this js.Value, args []js.Value) any {
		r.releasePendingPair()
		if r.isDone() {
			return nil
		}
		ConsoleLog("gothic: hashing the body of", url, "failed, sending unsigned")
		next()
		return nil
	})

	digestPromise, ok, _ := safeFetchCall(subtle, "digest", "SHA-256", buf)
	if !ok {
		onOK.Release()
		onErr.Release()
		if r.isDone() {
			return
		}
		ConsoleLog("gothic: hashing the body of", url, "failed, sending unsigned")
		next()
		return
	}
	if !r.attachPending(release) {
		release()
		return
	}
	// then(f, c), never .then(f).catch(c) — same paired-promise rule as wireFetch.
	js.Global().Call("__gothicScopedThen", r.token, digestPromise, onOK, onErr)
}

// fetchErrorMessage extracts a readable message from a JS rejection reason:
// a string as-is, an Error object's message, or the fallback for anything else.
func fetchErrorMessage(v js.Value, fallback string) string {
	if v.Type() == js.TypeString {
		return v.String()
	}
	if v.Type() == js.TypeObject {
		msg := v.Get("message")
		if msg.Type() == js.TypeString && msg.String() != "" {
			return msg.String()
		}
	}
	return fallback
}

// safeFetchCall invokes target[method](args...) through the shared JS try/catch
// bridge when gothic-core.js provides __gothicTryCall. A synchronous throw in
// JS would otherwise become an uncatchable Go panic on wasm32 (TinyGo has no
// recover); the bridge returns it as data so the request can settle cleanly.
// Falls back to a direct call for standalone runtimes without the helper.
func safeFetchCall(target js.Value, method string, args ...any) (js.Value, bool, string) {
	try := js.Global().Get("__gothicTryCall")
	if try.Type() != js.TypeFunction {
		return target.Call(method, args...), true, ""
	}
	callArgs := make([]any, 0, len(args)+2)
	callArgs = append(callArgs, target, method)
	callArgs = append(callArgs, args...)
	res := js.Global().Call("__gothicTryCall", callArgs...)
	if res.Get("ok").Bool() {
		return res.Get("v"), true, ""
	}
	return js.Undefined(), false, res.Get("e").String()
}
