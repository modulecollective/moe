//go:build unix

package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestConversationCommandInheritsSupervisingWorkerGroup(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	observed := false
	err = RunConversationCommand(ctx, shell, []string{"-c", `printf '{"pid":%d}\n' $$`}, os.Environ(), t.TempDir(), "", func(raw []byte) error {
		var value struct {
			PID int `json:"pid"`
		}
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		group, err := syscall.Getpgid(value.PID)
		if err != nil {
			return err
		}
		if group != syscall.Getpgrp() {
			t.Errorf("native escaped worker group: got %d want %d", group, syscall.Getpgrp())
		}
		observed = true
		return nil
	})
	if err != nil || !observed {
		t.Fatalf("native group probe: observed %v %v", observed, err)
	}
}

func TestQuotaControlPeerInheritsSupervisingWorkerGroup(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := StartWorkerJSONLines(ctx, shell, []string{"-c", `printf 'ready\n'; read ignored`}, os.Environ(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err := p.Next(); err != nil {
		t.Fatal(err)
	}
	group, err := syscall.Getpgid(p.cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if group != syscall.Getpgrp() {
		t.Fatalf("quota peer escaped worker group: got %d want %d", group, syscall.Getpgrp())
	}
	cancel()
	if _, err := p.Next(); err == nil {
		t.Fatal("quota admission read survived cancellation")
	}
}
