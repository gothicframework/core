//go:build js && wasm

// Command fetch_consumer is a compile-only fixture proving the cancellable
// Fetch surface builds under GOOS=js GOARCH=wasm with a standard context.Context
// value (which satisfies FetchContextSignal structurally).
package main

import (
	"context"
	"errors"
	"time"

	. "github.com/gothicframework/core/wasm/wasm-runtime/runtime"
)

func main() {
	h := FetchCancelable("/api/slow")
	h.Cancel()
	if res := <-h.Result; errors.Is(res.Err, ErrFetchCancelled) {
		ConsoleLog("cancelled")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if res := <-FetchChanContext(ctx, "/api/slow"); errors.Is(res.Err, ErrFetchTimeout) {
		ConsoleLog("timed out")
	}
	if _, err := FetchContext(ctx, "/api/slow"); errors.Is(err, ErrFetchCancelled) {
		ConsoleLog("context cancelled")
	}
	FetchAsyncContext(ctx, "/api/slow", FetchConfig{}, func(_ Response, err error) {
		if errors.Is(err, ErrFetchCancelled) {
			ConsoleLog("callback cancelled")
		}
	})
	hcb := FetchAsyncCancelable("/api/slow", FetchConfig{}, func(_ Response, err error) {
		_ = err
	})
	hcb.Cancel()
	_ = <-hcb.Result

	select {
	case <-GothicHaltChan():
		return
	}
}
