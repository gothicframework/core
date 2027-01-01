//go:build !js || !wasm

package runtime_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestFetchCancelableJSWasmSuite runs the real Go/WASM runtime test suite for
// the cancellable Fetch API (handle, context, channel, and callback forms) (fetchcancel_test.go, //go:build js && wasm) under
// the Go js/wasm runner. The host go test binary cannot compile dom.go /
// fetchcancel.go, so this is the automated entry point that proves the
// browser-side state machine, scope teardown delivery, and race guards.
//
// Skipped when the Go toolchain or Node (used by go_js_wasm_exec) is absent.
func TestFetchCancelableJSWasmSuite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping js/wasm subprocess test in -short mode")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH; skipping js/wasm fetch cancellation tests")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not on PATH; skipping js/wasm fetch cancellation tests")
	}
	gorootOut, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Skipf("go env GOROOT failed: %v", err)
	}
	goroot := strings.TrimSpace(string(gorootOut))
	runnerDir := filepath.Join(goroot, "lib", "wasm")
	if _, err := os.Stat(filepath.Join(runnerDir, "go_js_wasm_exec")); err != nil {
		t.Skipf("go_js_wasm_exec not found under %s: %v", runnerDir, err)
	}

	root := moduleRoot(t)
	cmd := exec.Command("go", "test", "./wasm/wasm-runtime/runtime",
		"-run", "^(TestFetchCancelable|TestFetchAsync|TestFetchContext|TestFetchBody)",
		"-count=1", "-timeout", "90s")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"GOOS=js",
		"GOARCH=wasm",
		"GOWORK=off",
		"PATH="+runnerDir+string(os.PathListSeparator)+os.Getenv("PATH"),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("js/wasm fetch cancellation tests failed: %v\n%s", err, out)
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 12; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("could not locate module root (go.mod)")
	return ""
}
