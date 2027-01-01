//go:build js && wasm

package runtime

import (
	"context"
	"errors"
	"strings"
	"syscall/js"
	"testing"
	"time"
)

const fetchTestHarness = `
(() => {
  const g = globalThis;
  const RealAC = g.AbortController;
  g.AbortController = class extends RealAC {
    constructor() {
      super();
      this.__abortCalls = 0;
      g.__test.controllers.push(this);
    }
    abort() {
      this.__abortCalls++;
      return super.abort();
    }
  };
  g.__gothic_registry = {};
  g.__gothicFindScope = function() { return ''; };
  g.__gothicScopedThen = function(reg, promise, ok, fail) {
    g.__test.tokens.push(reg);
    promise.then(function(value) { if (!reg.__unmounted) return ok(value); },
                 function(err) { if (!reg.__unmounted) return fail(err); });
  };
  g.__gothicTryCall = function(target, method) {
    try {
      var args = Array.prototype.slice.call(arguments, 2);
      return { ok: true, v: target[method].apply(target, args) };
    } catch (e) {
      return { ok: false, e: String(e) };
    }
  };
  const origError = console.error;
  console.error = function() {
    var msg = Array.prototype.slice.call(arguments).map(String).join(' ');
    g.__test.errors.push(msg);
    return origError.apply(console, arguments);
  };
  const enc = new TextEncoder();
  g.__test = {
    errors: [], calls: [], controllers: [], tokens: [], pending: [], bodyPending: [],
    digestPending: [], fetchCount: 0, mode: 'manual',
    reset: function() {
      g.__gothic_registry = {};
      this.errors = []; this.calls = []; this.controllers = []; this.tokens = [];
      this.pending = []; this.bodyPending = []; this.digestPending = [];
      this.fetchCount = 0; this.mode = 'manual'; this.ignoreAbort = false;
    },
    setProvider: function(p) {
      g.location = { origin: 'https://app.test' };
      g.document = {
        querySelector: function(sel) {
          if (p === 'AWS' && sel === 'meta[name="gothic-provider"]') {
            return { getAttribute: function(n) { return n === 'content' ? 'AWS' : null; } };
          }
          return null;
        }
      };
    },
    installCrypto: function() {
      var subtle = {
        digest: function(alg, data) {
          return new Promise(function(resolve, reject) {
            g.__test.digestPending.push({ resolve: resolve, reject: reject });
          });
        }
      };
      Object.defineProperty(g, 'crypto', { value: { subtle: subtle }, configurable: true });
    },
    resolveDigest: function(i) {
      var d = this.digestPending[i];
      d.resolve(new Uint8Array(32).buffer);
    },
    resolveHeaders: function(i, status, headersPairs) {
      var e = this.pending[i];
      e.resolve({
        status: status,
        headers: { forEach: function(cb) { (headersPairs || []).forEach(function(p) { cb(p[1], p[0]); }); } },
        arrayBuffer: function() { return Promise.resolve(enc.encode('ok').buffer); }
      });
    },
    rejectHeaders: function(i, msg) {
      this.pending[i].reject(new Error(msg));
    },
    stallHeadersMode: function() {
      this.mode = 'stall';
    },
    successMode: function() {
      this.mode = 'success';
    },
    bodyStallMode: function() {
      this.mode = 'body-stall';
    },
    resolveBody: function(i, text) {
      this.bodyPending[i].resolve(enc.encode(text).buffer);
    },
    rejectBody: function(i, msg) {
      this.bodyPending[i].reject(new Error(msg));
    },
    signalAborted: function(i) {
      var c = this.controllers[i];
      return !!(c && c.signal.aborted);
    },
    abortCalls: function(i) {
      var c = this.controllers[i];
      return c ? c.__abortCalls : 0;
    },
    liveHooks: function(scope) {
      var reg = g.__gothic_registry[scope || '_default'];
      if (!reg || !reg.__onUnmounts) return 0;
      var n = 0;
      for (var i = 0; i < reg.__onUnmounts.length; i++) if (reg.__onUnmounts[i]) n++;
      return n;
    },
    hookArrayLength: function(scope) {
      var reg = g.__gothic_registry[scope || '_default'];
      if (!reg || !reg.__onUnmounts) return 0;
      return reg.__onUnmounts.length;
    },
    teardown: function(scope) {
      var id = scope || '_default';
      var reg = g.__gothic_registry[id];
      if (!reg) return;
      reg.__unmounted = true;
      if (reg.__onUnmounts) {
        for (var i = 0; i < reg.__onUnmounts.length; i++) {
          var F = reg.__onUnmounts[i];
          if (F) { try { F(); } catch (e) { g.__test.errors.push(String(e)); } }
        }
      }
      delete g.__gothic_registry[id];
    },
    allTokensClosed: function() {
      for (var i = 0; i < this.tokens.length; i++) if (!this.tokens[i].__unmounted) return false;
      return true;
    }
  };
  g.fetch = function(url, init) {
    const T = g.__test;
    T.fetchCount++;
    T.calls.push({ url: url, method: init && init.method, signal: init && init.signal });
    if (T.mode === 'sync-throw') throw new Error('sync boom');
    if (T.mode === 'network-error') return Promise.reject(new Error('network boom'));
    if (T.mode === 'success') {
      return new Promise(function(resolve) {
        resolve({
          status: 201,
          headers: { forEach: function(cb) { cb('text/plain', 'content-type'); } },
          arrayBuffer: function() { return Promise.resolve(enc.encode('hello').buffer); }
        });
      });
    }
    if (T.mode === 'body-stall') {
      return new Promise(function(resolve) {
        resolve({
          status: 200,
          headers: { forEach: function(cb) { cb('text/plain', 'content-type'); } },
          arrayBuffer: function() {
            return new Promise(function(res, rej) { T.bodyPending.push({ resolve: res, reject: rej }); });
          }
        });
      });
    }
    // stall mode: a promise controlled by the test.
    return new Promise(function(resolve, reject) {
      var entry = { url: url, signal: init && init.signal, resolve: resolve, reject: reject, settled: false };
      T.pending.push(entry);
      if (init && init.signal && !T.ignoreAbort) {
        init.signal.addEventListener('abort', function() {
          if (!entry.settled) {
            entry.settled = true;
            reject(new Error('AbortError: signal is aborted'));
          }
        });
      }
    });
  };
})();
`

var fetchHarnessInstalled bool

func setupFetchTest(t *testing.T) {
	t.Helper()
	if !fetchHarnessInstalled {
		js.Global().Call("eval", fetchTestHarness)
		fetchHarnessInstalled = true
	}
	resetFetchTest(t, "GCP")
}

func resetFetchTest(t *testing.T, provider string) {
	t.Helper()
	providerIsAWSOnce.done = false
	providerIsAWSOnce.val = false
	js.Global().Get("__test").Call("reset")
	js.Global().Get("__test").Call("setProvider", provider)
	js.Global().Get("__test").Call("installCrypto")
}

func testCall(name string, args ...any) js.Value {
	return js.Global().Get("__test").Call(name, args...)
}

func testGet(name string) js.Value {
	return js.Global().Get("__test").Get(name)
}

func waitTick() {
	done := make(chan struct{}, 1)
	var f js.Func
	f = js.FuncOf(func(js.Value, []js.Value) any {
		done <- struct{}{}
		return nil
	})
	js.Global().Call("setTimeout", f, 0)
	<-done
	f.Release()
}

func recvResult(t *testing.T, ch <-chan FetchResult) FetchResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for FetchResult")
		return FetchResult{}
	}
}

func expectNoSecondResult(t *testing.T, ch <-chan FetchResult) {
	t.Helper()
	waitTick()
	select {
	case r := <-ch:
		t.Fatalf("unexpected second FetchResult: %+v", r)
	default:
	}
}

func expectNoConsoleErrors(t *testing.T) {
	t.Helper()
	errs := testGet("errors")
	if errs.Length() == 0 {
		return
	}
	var msgs []string
	for i := 0; i < errs.Length(); i++ {
		msgs = append(msgs, errs.Index(i).String())
	}
	joined := strings.Join(msgs, "; ")
	if strings.Contains(joined, "released function") || strings.Contains(joined, "Reflect") {
		t.Fatalf("console errors from released callbacks: %s", joined)
	}
	t.Fatalf("unexpected console errors: %s", joined)
}

func TestFetchCancelableSuccess(t *testing.T) {
	setupFetchTest(t)
	testCall("successMode")
	h := FetchCancelable("/api/hello", FetchConfig{Method: "GET"})
	res := recvResult(t, h.Result)
	if res.Err != nil {
		t.Fatalf("Err = %v, want nil", res.Err)
	}
	if res.Response.Status != 201 || res.Response.Text() != "hello" ||
		res.Response.Headers["content-type"] != "text/plain" {
		t.Fatalf("unexpected response: %+v", res.Response)
	}
	// Terminal transition clears the unmount hook and closes all reaction tokens.
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks after success = %d, want 0", got)
	}
	if !testCall("allTokensClosed").Bool() {
		t.Fatal("reaction tokens not closed after success")
	}
	// Cancel after terminal is a no-op: no abort, no second result.
	h.Cancel()
	expectNoSecondResult(t, h.Result)
	if got := testCall("abortCalls", 0).Int(); got != 0 {
		t.Fatalf("abort calls after success = %d, want 0", got)
	}
	expectNoConsoleErrors(t)
}

func TestFetchCancelableStalledHeadersCancel(t *testing.T) {
	setupFetchTest(t)
	h := FetchCancelable("/api/stall")
	if got := testCall("liveHooks", "_default").Int(); got != 1 {
		t.Fatalf("live hooks while in flight = %d, want 1", got)
	}
	h.Cancel()
	res := recvResult(t, h.Result)
	if !errors.Is(res.Err, ErrFetchCancelled) {
		t.Fatalf("Err = %v, want ErrFetchCancelled", res.Err)
	}
	if !testCall("signalAborted", 0).Bool() {
		t.Fatal("AbortSignal was not aborted")
	}
	if got := testCall("abortCalls", 0).Int(); got != 1 {
		t.Fatalf("abort calls = %d, want 1", got)
	}
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks after cancel = %d, want 0", got)
	}
	if !testCall("allTokensClosed").Bool() {
		t.Fatal("reaction tokens not closed after cancel")
	}
	// Duplicate Cancel and late promise settlement must not double-send or
	// invoke released callbacks.
	h.Cancel()
	h.Cancel()
	waitTick() // aborted promise rejection has settled by now
	expectNoSecondResult(t, h.Result)
	if got := testCall("abortCalls", 0).Int(); got != 1 {
		t.Fatalf("abort calls after duplicate Cancel = %d, want 1", got)
	}
	expectNoConsoleErrors(t)
}

func TestFetchCancelableStalledBodyCancel(t *testing.T) {
	setupFetchTest(t)
	testCall("bodyStallMode")
	h := FetchCancelable("/api/body")
	// Wait until the body read has started (headers resolved, arrayBuffer pending).
	for i := 0; i < 50 && testGet("bodyPending").Length() == 0; i++ {
		waitTick()
	}
	if testGet("bodyPending").Length() == 0 {
		t.Fatal("body promise was not attached")
	}
	h.Cancel()
	res := recvResult(t, h.Result)
	if !errors.Is(res.Err, ErrFetchCancelled) {
		t.Fatalf("Err = %v, want ErrFetchCancelled", res.Err)
	}
	if got := testCall("abortCalls", 0).Int(); got != 1 {
		t.Fatalf("abort calls = %d, want 1", got)
	}
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks after body cancel = %d, want 0", got)
	}
	if !testCall("allTokensClosed").Bool() {
		t.Fatal("reaction tokens not closed after body cancel")
	}
	// Late body rejection and resolution after cancel are suppressed.
	testCall("rejectBody", 0, "late body rejection")
	waitTick()
	expectNoSecondResult(t, h.Result)
	expectNoConsoleErrors(t)
}

func TestFetchCancelablePreDispatchDuringSigning(t *testing.T) {
	setupFetchTest(t)
	resetFetchTest(t, "AWS")
	h := FetchCancelable("/api/signed", FetchConfig{Method: "POST", Body: "hello"})
	if got := testGet("fetchCount").Int(); got != 0 {
		t.Fatalf("fetch count while hashing = %d, want 0", got)
	}
	if got := testGet("digestPending").Length(); got != 1 {
		t.Fatalf("digest pending = %d, want 1", got)
	}
	h.Cancel()
	res := recvResult(t, h.Result)
	if !errors.Is(res.Err, ErrFetchCancelled) {
		t.Fatalf("Err = %v, want ErrFetchCancelled", res.Err)
	}
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks after pre-dispatch cancel = %d, want 0", got)
	}
	// Delayed digest completion after cancellation must not dispatch.
	testCall("resolveDigest", 0)
	waitTick()
	if got := testGet("fetchCount").Int(); got != 0 {
		t.Fatalf("fetch count after late digest = %d, want 0", got)
	}
	if got := testGet("controllers").Length(); got != 0 {
		t.Fatalf("controllers created after pre-dispatch cancel = %d, want 0", got)
	}
	expectNoSecondResult(t, h.Result)
	expectNoConsoleErrors(t)
}

func TestFetchCancelablePreDispatchContextAlreadyCancelled(t *testing.T) {
	setupFetchTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ch := FetchChanContext(ctx, "/api/never")
	res := recvResult(t, ch)
	if !errors.Is(res.Err, ErrFetchCancelled) {
		t.Fatalf("Err = %v, want ErrFetchCancelled", res.Err)
	}
	if got := testGet("fetchCount").Int(); got != 0 {
		t.Fatalf("fetch count for pre-cancelled context = %d, want 0", got)
	}
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks = %d, want 0", got)
	}
	expectNoConsoleErrors(t)
}

func TestFetchCancelableTimeout(t *testing.T) {
	setupFetchTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	ch := FetchChanContext(ctx, "/api/timeout")
	res := recvResult(t, ch)
	if !errors.Is(res.Err, ErrFetchTimeout) {
		t.Fatalf("Err = %v, want ErrFetchTimeout", res.Err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("timeout took too long: %v", time.Since(start))
	}
	if !testCall("signalAborted", 0).Bool() {
		t.Fatal("AbortSignal not aborted on timeout")
	}
	if got := testCall("abortCalls", 0).Int(); got != 1 {
		t.Fatalf("abort calls = %d, want 1", got)
	}
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks after timeout = %d, want 0", got)
	}
	expectNoConsoleErrors(t)
}

func TestFetchContextBlockingSuccessAndCancel(t *testing.T) {
	setupFetchTest(t)
	testCall("successMode")
	resp, err := FetchContext(nil, "/api/blocking")
	if err != nil {
		t.Fatalf("Err = %v, want nil", err)
	}
	if resp.Status != 201 || resp.Text() != "hello" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	resetFetchTest(t, "GCP")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		waitTick()
		cancel()
	}()
	_, err = FetchContext(ctx, "/api/blocking-cancel")
	if !errors.Is(err, ErrFetchCancelled) {
		t.Fatalf("Err = %v, want ErrFetchCancelled", err)
	}
	if !testCall("signalAborted", 0).Bool() {
		t.Fatal("AbortSignal not aborted on context cancel")
	}
	expectNoConsoleErrors(t)
}

func TestFetchCancelableSyncThrowAndNetworkError(t *testing.T) {
	setupFetchTest(t)
	// Sync throw from fetch is converted into one ordinary failure result.
	js.Global().Get("__test").Set("mode", "sync-throw")
	h := FetchCancelable("/api/boom")
	res := recvResult(t, h.Result)
	if res.Err == nil || errors.Is(res.Err, ErrFetchCancelled) || errors.Is(res.Err, ErrFetchTimeout) {
		t.Fatalf("sync-throw Err = %v, want ordinary failure", res.Err)
	}
	if !strings.Contains(res.Err.Error(), "sync boom") {
		t.Fatalf("sync-throw Err = %q, want containing %q", res.Err.Error(), "sync boom")
	}
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks after sync throw = %d, want 0", got)
	}
	expectNoConsoleErrors(t)

	// Promise rejection from fetch is delivered as an ordinary failure.
	resetFetchTest(t, "GCP")
	js.Global().Get("__test").Set("mode", "network-error")
	h2 := FetchCancelable("/api/net")
	res2 := recvResult(t, h2.Result)
	if res2.Err == nil || !strings.Contains(res2.Err.Error(), "network boom") {
		t.Fatalf("network-error Err = %v, want network boom", res2.Err)
	}
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks after network error = %d, want 0", got)
	}
	expectNoConsoleErrors(t)
}

func TestFetchCancelableImmediateCompletionVsCancel(t *testing.T) {
	setupFetchTest(t)
	testCall("successMode")
	h := FetchCancelable("/api/fast")
	// Cancel before the promise microtask runs: the token closes first, so the
	// late success callback must not be invoked and only cancellation lands.
	h.Cancel()
	res := recvResult(t, h.Result)
	if !errors.Is(res.Err, ErrFetchCancelled) {
		t.Fatalf("Err = %v, want ErrFetchCancelled", res.Err)
	}
	expectNoSecondResult(t, h.Result)
	expectNoConsoleErrors(t)
}

func TestFetchCancelableScopeUnmountSiblingAndRemount(t *testing.T) {
	setupFetchTest(t)
	// Keep old scope-A request's promise pending across abort so its late
	// rejection can be replayed after the scope-ID remount.
	js.Global().Get("__test").Set("ignoreAbort", true)
	var hA, hB *FetchHandle
	RunInScope("scope-A", func() { hA = FetchCancelable("/a") })
	RunInScope("scope-B", func() { hB = FetchCancelable("/b") })

	if got := testCall("liveHooks", "scope-A").Int(); got != 1 {
		t.Fatalf("scope-A live hooks = %d, want 1", got)
	}
	if got := testCall("liveHooks", "scope-B").Int(); got != 1 {
		t.Fatalf("scope-B live hooks = %d, want 1", got)
	}

	// Tear down A only: A gets the terminal cancellation, B stays alive.
	testCall("teardown", "scope-A")
	resA := recvResult(t, hA.Result)
	if !errors.Is(resA.Err, ErrFetchCancelled) {
		t.Fatalf("scope-A Err = %v, want ErrFetchCancelled", resA.Err)
	}
	if !testCall("signalAborted", 0).Bool() {
		t.Fatal("scope-A AbortSignal was not aborted on teardown")
	}
	if testCall("signalAborted", 1).Bool() {
		t.Fatal("scope-B AbortSignal was aborted by sibling teardown")
	}
	select {
	case r := <-hB.Result:
		t.Fatalf("scope-B settled early: %+v", r)
	default:
	}

	// Remount with the same scope ID; a stale promise from old A must never
	// deliver into the new request or the replacement scope.
	var ha2 *FetchHandle
	RunInScope("scope-A", func() { ha2 = FetchCancelable("/a-remount") })
	// Late settle of the old scope-A request: suppressed silently by its closed
	// per-request token, never delivered to the replacement request.
	testCall("rejectHeaders", 0, "late old rejection")
	waitTick()
	select {
	case r := <-ha2.Result:
		t.Fatalf("replacement scope-A request settled by stale callback: %+v", r)
	default:
	}

	// Resolve B normally and the replacement A request normally.
	testCall("resolveHeaders", 1, 200)
	waitTick()
	resB := recvResult(t, hB.Result)
	if resB.Err != nil || resB.Response.Status != 200 {
		t.Fatalf("scope-B result = %+v, want success 200", resB)
	}
	testCall("resolveHeaders", 2, 202)
	resA2 := recvResult(t, ha2.Result)
	if resA2.Err != nil || resA2.Response.Status != 202 {
		t.Fatalf("remounted scope-A result = %+v, want success 202", resA2)
	}
	if got := testCall("liveHooks", "scope-B").Int(); got != 0 {
		t.Fatalf("scope-B live hooks = %d, want 0", got)
	}
	expectNoConsoleErrors(t)
}

func TestFetchCancelableRepeatedSettlesNoHookGrowth(t *testing.T) {
	setupFetchTest(t)
	for i := 0; i < 30; i++ {
		h := FetchCancelable("/api/poll")
		h.Cancel()
		res := recvResult(t, h.Result)
		if !errors.Is(res.Err, ErrFetchCancelled) {
			t.Fatalf("iteration %d: Err = %v, want ErrFetchCancelled", i, res.Err)
		}
	}
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks after 30 cancels = %d, want 0", got)
	}
	// Freed hook slots are reused, so the per-scope array stays bounded.
	if got := testCall("hookArrayLength", "_default").Int(); got > 1 {
		t.Fatalf("hook array length after 30 cancels = %d, want <= 1", got)
	}
	waitTick()
	expectNoConsoleErrors(t)
}

func TestFetchContextScopeTeardownUnblocks(t *testing.T) {
	setupFetchTest(t)
	js.Global().Get("__test").Set("ignoreAbort", true)
	var hB *FetchHandle
	RunInScope("ctx-B", func() { hB = FetchCancelable("/ctx-b") })
	done := make(chan FetchResult, 1)
	go func() {
		RunInScope("ctx-A", func() {
			var res FetchResult
			res.Response, res.Err = FetchContext(nil, "/ctx-a")
			done <- res
		})
	}()
	for i := 0; i < 50 && testGet("fetchCount").Int() < 2; i++ {
		waitTick()
	}
	if got := testGet("fetchCount").Int(); got != 2 {
		t.Fatalf("fetchCount = %d, want 2", got)
	}
	testCall("teardown", "ctx-A")
	res := recvResult(t, done)
	if !errors.Is(res.Err, ErrFetchCancelled) {
		t.Fatalf("FetchContext err = %v, want ErrFetchCancelled", res.Err)
	}
	if !testCall("signalAborted", 1).Bool() {
		t.Fatal("FetchContext AbortSignal not aborted on scope teardown")
	}
	if testCall("signalAborted", 0).Bool() {
		t.Fatal("sibling scope aborted by FetchContext teardown")
	}
	testCall("teardown", "ctx-B")
	if r := recvResult(t, hB.Result); !errors.Is(r.Err, ErrFetchCancelled) {
		t.Fatalf("sibling result = %v, want ErrFetchCancelled after its own teardown", r.Err)
	}
	expectNoConsoleErrors(t)
}

func TestFetchAsyncContextSuccessScopeAndCancel(t *testing.T) {
	setupFetchTest(t)
	testCall("successMode")
	type cbRes struct {
		resp  Response
		err   error
		scope string
	}
	got := make(chan cbRes, 1)
	RunInScope("scope-cb", func() {
		FetchAsyncContext(nil, "/cb", FetchConfig{Method: "GET"}, func(resp Response, err error) {
			got <- cbRes{resp: resp, err: err, scope: CaptureScope()}
		})
	})
	select {
	case r := <-got:
		if r.err != nil || r.resp.Status != 201 || r.resp.Text() != "hello" {
			t.Fatalf("callback result = (%+v, %v), want 201 hello", r.resp, r.err)
		}
		if r.scope != "scope-cb" {
			t.Fatalf("callback scope = %q, want scope-cb", r.scope)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for FetchAsyncContext callback")
	}
	// Exactly one invocation; cancel after success does nothing.
	waitTick()
	select {
	case r := <-got:
		t.Fatalf("callback invoked twice: %+v", r)
	default:
	}
	expectNoConsoleErrors(t)

	// Context cancellation invokes done once with ErrFetchCancelled.
	resetFetchTest(t, "GCP")
	ctx, cancel := context.WithCancel(context.Background())
	got2 := make(chan cbRes, 1)
	FetchAsyncContext(ctx, "/cb-cancel", FetchConfig{}, func(resp Response, err error) {
		got2 <- cbRes{resp: resp, err: err}
	})
	cancel()
	select {
	case r := <-got2:
		if !errors.Is(r.err, ErrFetchCancelled) {
			t.Fatalf("callback err = %v, want ErrFetchCancelled", r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cancelled FetchAsyncContext callback")
	}
	if !testCall("signalAborted", 0).Bool() {
		t.Fatal("AbortSignal not aborted by FetchAsyncContext context cancel")
	}
	waitTick()
	select {
	case r := <-got2:
		t.Fatalf("cancel callback invoked twice: %+v", r)
	default:
	}
	expectNoConsoleErrors(t)
}

func TestFetchAsyncCancelableCallbackAndTeardown(t *testing.T) {
	setupFetchTest(t)
	// Explicit handle Cancel invokes done once and result channel settles once.
	type cbRes struct {
		err error
	}
	got := make(chan cbRes, 1)
	h := FetchAsyncCancelable("/cb-handle", FetchConfig{Method: "GET"}, func(resp Response, err error) {
		got <- cbRes{err: err}
	})
	h.Cancel()
	h.Cancel()
	select {
	case r := <-got:
		if !errors.Is(r.err, ErrFetchCancelled) {
			t.Fatalf("callback err = %v, want ErrFetchCancelled", r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for FetchAsyncCancelable callback")
	}
	res := recvResult(t, h.Result)
	if !errors.Is(res.Err, ErrFetchCancelled) {
		t.Fatalf("handle err = %v, want ErrFetchCancelled", res.Err)
	}
	waitTick()
	select {
	case r := <-got:
		t.Fatalf("callback invoked twice: %+v", r)
	default:
	}
	expectNoConsoleErrors(t)

	// Scope teardown suppresses done (no user callback after teardown) while
	// the handle Result still delivers the terminal cancellation.
	resetFetchTest(t, "GCP")
	js.Global().Get("__test").Set("ignoreAbort", true)
	gotTeardown := make(chan error, 1)
	var hTeardown *FetchHandle
	RunInScope("scope-cb-td", func() {
		hTeardown = FetchAsyncCancelable("/cb-teardown", FetchConfig{}, func(resp Response, err error) {
			gotTeardown <- err
		})
	})
	testCall("teardown", "scope-cb-td")
	if res := recvResult(t, hTeardown.Result); !errors.Is(res.Err, ErrFetchCancelled) {
		t.Fatalf("teardown handle err = %v, want ErrFetchCancelled", res.Err)
	}
	waitTick()
	select {
	case err := <-gotTeardown:
		t.Fatalf("done invoked after scope teardown with err=%v", err)
	default:
	}
	if got := testCall("liveHooks", "scope-cb-td").Int(); got != 0 {
		// Registry was deleted by teardown; getter returns 0 when absent.
		t.Fatalf("live hooks after teardown = %d, want 0", got)
	}
	expectNoConsoleErrors(t)

	// Context deadline invokes done with ErrFetchTimeout.
	resetFetchTest(t, "GCP")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	gotTimeout := make(chan error, 1)
	FetchAsyncContext(ctx, "/cb-timeout", FetchConfig{}, func(resp Response, err error) {
		gotTimeout <- err
	})
	select {
	case err := <-gotTimeout:
		if !errors.Is(err, ErrFetchTimeout) {
			t.Fatalf("timeout callback err = %v, want ErrFetchTimeout", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for FetchAsyncContext timeout callback")
	}
	expectNoConsoleErrors(t)
}

func TestFetchCancelableWholeInstanceHalt(t *testing.T) {
	setupFetchTest(t)
	defer func() {
		activeFetchesMu.Lock()
		activeFetchesOff = false
		activeFetchesMu.Unlock()
	}()
	h1 := FetchCancelable("/halt1")
	h2 := FetchCancelable("/halt2")
	haltCb := make(chan error, 1)
	h3 := FetchAsyncCancelable("/halt3", FetchConfig{}, func(resp Response, err error) {
		haltCb <- err
	})
	cancelActiveFetchesOnHalt()
	res1 := recvResult(t, h1.Result)
	res2 := recvResult(t, h2.Result)
	res3 := recvResult(t, h3.Result)
	if !errors.Is(res1.Err, ErrFetchCancelled) || !errors.Is(res2.Err, ErrFetchCancelled) ||
		!errors.Is(res3.Err, ErrFetchCancelled) {
		t.Fatalf("halt results = (%v, %v, %v), want ErrFetchCancelled", res1.Err, res2.Err, res3.Err)
	}
	if got := testCall("liveHooks", "_default").Int(); got != 0 {
		t.Fatalf("live hooks after halt = %d, want 0", got)
	}
	for i := 0; i < 3; i++ {
		if !testCall("signalAborted", i).Bool() {
			t.Fatalf("halt did not abort pending signal %d", i)
		}
	}
	waitTick()
	select {
	case err := <-haltCb:
		t.Fatalf("callback invoked after halt with err=%v", err)
	default:
	}
	expectNoConsoleErrors(t)
}
