package gittest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// PushGate is a pre-receive hook on a bare remote that holds the first
// push to reach it until the test releases it, so a rival push can land
// in between: the server-side compare-and-swap race made deterministic
// with a handshake rather than a sleep. Every push that reaches the
// hook is counted; a push with nothing to send never reaches it.
type PushGate struct {
	t   *testing.T
	dir string
}

// HoldFirstPush installs the gate on bare. With refuse set, every push
// is declined after being counted and none is held.
func HoldFirstPush(t *testing.T, bare string, refuse bool) *PushGate {
	t.Helper()
	dir := t.TempDir()
	body := `#!/bin/sh
cat >/dev/null
echo push >>"` + filepath.Join(dir, "count") + `"
`
	if refuse {
		body += "echo 'pre-receive: declined' >&2\nexit 1\n"
	} else {
		body += `if mkdir "` + filepath.Join(dir, "held") + `" 2>/dev/null; then
	while [ ! -e "` + filepath.Join(dir, "release") + `" ]; do sleep 0.02; done
fi
exit 0
`
	}
	hook := filepath.Join(bare, "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	g := &PushGate{t: t, dir: dir}
	// A test that fails before releasing must not leave the held push
	// (and the hook's loop) running past its cleanup.
	t.Cleanup(g.Release)
	return g
}

// WaitHeld blocks until the first push is parked in the hook.
func (g *PushGate) WaitHeld() {
	g.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(g.dir, "held")); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	g.t.Fatal("no push reached the pre-receive hook within 30s")
}

// Release lets the held push continue. Idempotent.
func (g *PushGate) Release() {
	_ = os.WriteFile(filepath.Join(g.dir, "release"), nil, 0o644)
}

// Count is how many pushes have reached the hook.
func (g *PushGate) Count() int {
	g.t.Helper()
	b, err := os.ReadFile(filepath.Join(g.dir, "count"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		g.t.Fatal(err)
	}
	return strings.Count(string(b), "push\n")
}
