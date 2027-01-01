//go:build !js || !wasm

package runtime

import (
	"errors"
)

// ErrFetchCancelled mirrors the WASM runtime sentinel: a cancellable fetch
// settled because of explicit Cancel, context cancellation, scope unmount, or
// instance halt.
var ErrFetchCancelled = errors.New("gothic: fetch cancelled")

// ErrFetchTimeout mirrors the WASM runtime sentinel: a context deadline
// expired before the request completed.
var ErrFetchTimeout = errors.New("gothic: fetch timeout")

// FetchContextSignal mirrors the minimal cancellation surface accepted by the
// WASM FetchContext/FetchChanContext functions. A context.Context satisfies it.
type FetchContextSignal interface {
	Done() <-chan struct{}
	Err() error
}

// FetchHandle mirrors the WASM runtime handle returned by FetchCancelable.
type FetchHandle struct {
	Result <-chan FetchResult
}

// Cancel is a no-op on the host build.
func (h *FetchHandle) Cancel() {}

// FetchCancelable returns a host no-op handle whose Result already carries one
// zero FetchResult, matching the FetchChan host stub discipline.
func FetchCancelable(url string, cfg ...FetchConfig) *FetchHandle {
	ch := make(chan FetchResult, 1)
	ch <- FetchResult{}
	return &FetchHandle{Result: ch}
}

// FetchContext is a host no-op mirror of the WASM blocking context fetch.
func FetchContext(ctx FetchContextSignal, url string, cfg ...FetchConfig) (Response, error) {
	return Response{}, nil
}

// FetchAsyncContext is a host no-op mirror of the WASM callback variant.
func FetchAsyncContext(ctx FetchContextSignal, url string, cfg FetchConfig, done func(Response, error)) {
}

// FetchAsyncCancelable returns a host no-op handle whose Result already carries
// one zero FetchResult (done is not invoked).
func FetchAsyncCancelable(url string, cfg FetchConfig, done func(Response, error)) *FetchHandle {
	ch := make(chan FetchResult, 1)
	ch <- FetchResult{}
	return &FetchHandle{Result: ch}
}

// FetchChanContext returns a host no-op buffered channel already carrying one
// zero FetchResult.
func FetchChanContext(ctx FetchContextSignal, url string, cfg ...FetchConfig) <-chan FetchResult {
	ch := make(chan FetchResult, 1)
	ch <- FetchResult{}
	return ch
}
