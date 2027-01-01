//go:build !js || !wasm

package runtime_test

import (
	"os"
	"os/exec"
	"testing"
)

// TestFetchConsumerBuildsUnderJSWasm compiles the cancellable-Fetch consumer
// fixture with the standard Go js/wasm toolchain. It proves the exported
// FetchCancelable / FetchChanContext / FetchContext surface, the sentinel errors
// and the FetchContextSignal interface link for GOOS=js GOARCH=wasm just like a
// generated ClientSideState main().
func TestFetchConsumerBuildsUnderJSWasm(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH; skipping js/wasm build gate")
	}
	const pkg = "github.com/gothicframework/core/wasm/wasm-runtime/testdata/fetch_consumer"
	cmd := exec.Command("go", "build", "-o", os.DevNull, pkg)
	cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm", "GOWORK=off")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("GOOS=js GOARCH=wasm go build of fetch consumer failed: %v\n%s", err, b)
	}
}
