package e2e

import (
	"os"
	"sync/atomic"
	"testing"
)

// builtBinDir is the temp dir barnBin built barn into, if a test
// needed it.
var builtBinDir atomic.Value

// TestMain removes what tests shared across the whole run: the barn
// binary the Harness tests build (barnBin), ~70 MB in the temp dir.
func TestMain(m *testing.M) {
	code := m.Run()
	if dir, ok := builtBinDir.Load().(string); ok {
		os.RemoveAll(dir)
	}
	os.Exit(code)
}
