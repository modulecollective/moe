package serve

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestClientScripts runs the node tests over the shipped scripts (live.js
// and moe.js on a DOM stub), so `go test` covers them as CI does.
func TestClientScripts(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the client script tests")
	}
	files, err := filepath.Glob("testdata/*.cjs")
	if err != nil || len(files) == 0 {
		t.Fatalf("no client script tests: %v", err)
	}
	out, err := exec.Command(node, append([]string{"--test"}, files...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("node --test: %v\n%s", err, out)
	}
}
