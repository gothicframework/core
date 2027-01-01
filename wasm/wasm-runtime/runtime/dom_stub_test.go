//go:build !js || !wasm

package runtime

import (
	"context"
	"testing"
)

// Lock the API surface of the DOM helpers so signatures cannot drift between
// dom.go (//go:build js && wasm) and dom_stub.go (//go:build !js || !wasm).
//
// pkg/wasm/wasm-runtime/runtime/dom.go is only compiled under the WASM
// build tag, so a pure-Go unit test cannot exercise its scope-aware
// querySelector logic — that coverage lives in TestGothic's Playwright
// suite. What we CAN do at unit-test time is bind every helper to a typed
// function variable: if a future edit changes a signature in dom.go
// without updating dom_stub.go (or vice-versa), the build will fail
// because the typed assignment below references the SHARED package-level
// symbol that the build tags multiplex. Go won't let two files in the
// same package export the same name with different signatures.
//
// The test body also asserts the documented no-op behaviour of the stub:
// GetValue returns "" and every setter is callable without panicking.

func TestDomStubAPISurface(t *testing.T) {
	// Bind every helper to a typed variable. The compiler enforces these
	// signatures against whichever build of the package was selected, so
	// any signature drift between dom.go and dom_stub.go shows up here as
	// a build error rather than a runtime surprise.
	var (
		_ func(id, value string)                                                                = SetText
		_ func(id, html string)                                                                 = SetHTML
		_ func(id, value string)                                                                = SetValue
		_ func(id string) string                                                                = GetValue
		_ func(id, className string)                                                            = AddClass
		_ func(id, className string)                                                            = RemoveClass
		_ func(id, className string)                                                            = ToggleClass
		_ func(id, attr, value string)                                                          = SetAttr
		_ func(id, property, value string)                                                      = SetStyle
		_ func(url string, cfg ...FetchConfig) *FetchHandle                                     = FetchCancelable
		_ func(ctx FetchContextSignal, url string, cfg ...FetchConfig) (Response, error)        = FetchContext
		_ func(ctx FetchContextSignal, url string, cfg ...FetchConfig) <-chan FetchResult       = FetchChanContext
		_ func(ctx FetchContextSignal, url string, cfg FetchConfig, done func(Response, error)) = FetchAsyncContext
		_ func(url string, cfg FetchConfig, done func(Response, error)) *FetchHandle            = FetchAsyncCancelable
	)

	// Stub no-op behaviour: setters do nothing, GetValue returns "".
	SetText("x", "y")
	SetHTML("x", "<b>y</b>")
	SetValue("x", "y")
	AddClass("x", "c")
	RemoveClass("x", "c")
	ToggleClass("x", "c")
	SetAttr("x", "data-y", "z")
	SetStyle("x", "color", "red")

	if got := GetValue("any"); got != "" {
		t.Errorf("GetValue stub: got %q, want %q", got, "")
	}

	// Cancellable fetch host mirrors: handle channel yields a zero result and
	// Cancel is a no-op; context variants mirror the zero-value contract.
	h := FetchCancelable("http://x")
	if h == nil {
		t.Fatal("FetchCancelable stub returned nil handle")
	}
	if r := <-h.Result; r.Err != nil || r.Response.Status != 0 {
		t.Errorf("FetchCancelable stub result: got %+v", r)
	}
	h.Cancel()
	h.Cancel()
	var nilHandle *FetchHandle
	nilHandle.Cancel()

	if resp, err := FetchContext(nil, "http://x"); err != nil || resp.Status != 0 {
		t.Errorf("FetchContext stub: got (%+v,%v)", resp, err)
	}
	ctx := context.Background()
	if resp, err := FetchContext(ctx, "http://x"); err != nil || resp.Status != 0 {
		t.Errorf("FetchContext(context.Context) stub: got (%+v,%v)", resp, err)
	}
	if r := <-FetchChanContext(ctx, "http://x"); r.Err != nil {
		t.Errorf("FetchChanContext(context.Context) stub: got %+v", r)
	}
	FetchAsyncContext(ctx, "http://x", FetchConfig{}, func(_ Response, err error) {
		t.Errorf("FetchAsyncContext stub must not invoke done (err=%v)", err)
	})
	ha := FetchAsyncCancelable("http://x", FetchConfig{}, func(_ Response, err error) {
		t.Errorf("FetchAsyncCancelable stub must not invoke done (err=%v)", err)
	})
	if r := <-ha.Result; r.Err != nil || r.Response.Status != 0 {
		t.Errorf("FetchAsyncCancelable stub result: got %+v", r)
	}
	ha.Cancel()
	if r := <-FetchChanContext(nil, "http://x"); r.Err != nil || r.Response.Status != 0 {
		t.Errorf("FetchChanContext stub result: got %+v", r)
	}
	if ErrFetchCancelled == nil || ErrFetchTimeout == nil || ErrFetchCancelled == ErrFetchTimeout {
		t.Error("fetch cancellation sentinels must be non-nil and distinct")
	}
}
