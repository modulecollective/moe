package conversation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWorkerProcessHelper(t *testing.T) {
	mode := os.Getenv("MOE_TEST_CONVERSATION_WORKER")
	if mode == "" {
		return
	}
	if mode == "descendant" {
		select {}
	}
	if mode == "malformed" {
		fmt.Fprintln(os.Stdout, `{"version":1,"sequence":88,"kind":"status","payload":{"state":"replying"}}`)
		os.Exit(0)
	}
	err := ServeWorker(context.Background(), os.Stdin, os.Stdout, func(ctx context.Context, req WorkerRequest, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
			return WorkerResult{}, err
		}
		// This is the model-start boundary. It observes the real committed event,
		// so an ACK that raced ahead of checkpointing makes the helper fail.
		turn, err := (&Store{Root: req.Root}).Read(req.Execution.Turn.Reference.ID)
		if err != nil || len(turn.Events) < 2 || turn.Events[1].Kind != Status {
			return WorkerResult{}, errors.New("admission acknowledged before commit")
		}
		cwd, err := os.Getwd()
		if err != nil {
			return WorkerResult{}, err
		}
		if cwd != filepath.Join(req.Root, ".moe", "conversation", "agent") || os.Getenv("GIT_TERMINAL_PROMPT") != "0" {
			return WorkerResult{}, errors.New("worker did not get private headless cwd")
		}
		if err := os.WriteFile("native-started", []byte(req.Execution.Generation), 0o600); err != nil {
			return WorkerResult{}, err
		}
		if err := emit(Assistant, Message{ID: "reply", Text: "original structured reply", Partial: mode == "wait"}); err != nil {
			return WorkerResult{}, err
		}
		if mode == "wait" || mode == "leave-descendant" {
			child := exec.Command(os.Args[0], "-test.run=^TestWorkerProcessHelper$")
			child.Env = append(os.Environ(), "MOE_TEST_CONVERSATION_WORKER=descendant")
			child.Stdout, child.Stderr = os.Stdout, os.Stderr
			if err := child.Start(); err != nil {
				return WorkerResult{}, err
			}
			if err := os.WriteFile("descendant-started", []byte(fmt.Sprint(child.Process.Pid)), 0o600); err != nil {
				return WorkerResult{}, err
			}
			if mode == "wait" {
				_ = child.Wait()
			}
		}
		return WorkerResult{}, nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if mode == "exit-after-result" {
		fmt.Fprintln(os.Stderr, "exit after claimed completion")
		os.Exit(7)
	}
	os.Exit(0) // the test runner's own PASS line is not part of this protocol
}

func processExecution(t *testing.T, mode string) (*Store, Execution, Worker, *Spool) {
	t.Helper()
	t.Setenv("MOE_TEST_CONVERSATION_WORKER", mode)
	store := fixture(t)
	turn := accept(t, store, "request")
	owner := own(t, store)
	spool, err := owner.BeginSpool(store, turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { spool.Close() })
	worker := ProcessWorker(store.Root, os.Args[0], "-test.run=^TestWorkerProcessHelper$", "-test.timeout=20s")
	return store, Execution{Turn: turn, Generation: "generation"}, worker, spool
}

func TestWorkerProcessRecordsBeforeAckAndDrainsBeforeSuccess(t *testing.T) {
	store, x, worker, spool := processExecution(t, "normal")
	_, err := worker(context.Background(), x, func(kind string, payload any) error {
		if _, err := spool.Append(instant, kind, payload); err != nil {
			return err
		}
		return store.Checkpoint(x.Turn.Reference.ID, spool.Events(), nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(spool.Events()) != 3 || spool.Events()[2].Kind != Assistant {
		t.Fatal("worker output was not drained")
	}
	data, err := os.ReadFile(filepath.Join(store.Root, ".moe", "conversation", "agent", "native-started"))
	if err != nil || string(data) != "generation" {
		t.Fatalf("model boundary not reached: %s %v", data, err)
	}
	clean(t, store)
}

func TestWorkerProcessFailedCheckpointCannotReachNativeBoundary(t *testing.T) {
	store, x, worker, _ := processExecution(t, "normal")
	_, err := worker(context.Background(), x, func(string, any) error { return errors.New("checkpoint refused") })
	if err == nil || !strings.Contains(err.Error(), "checkpoint refused") {
		t.Fatalf("checkpoint error lost: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store.Root, ".moe", "conversation", "agent", "native-started")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("native execution outran refused admission")
	}
	clean(t, store)
}

func TestWorkerProcessExitAfterResultIsFailureAndKeepsOutput(t *testing.T) {
	store, x, worker, spool := processExecution(t, "exit-after-result")
	_, err := worker(context.Background(), x, func(kind string, payload any) error {
		if _, err := spool.Append(instant, kind, payload); err != nil {
			return err
		}
		return store.Checkpoint(x.Turn.Reference.ID, spool.Events(), nil)
	})
	if err == nil || !strings.Contains(err.Error(), "exit status 7") || !strings.Contains(err.Error(), "exit after claimed completion") {
		t.Fatalf("hidden child exit: %v", err)
	}
	turn, readErr := store.Read(x.Turn.Reference.ID)
	if readErr != nil || len(turn.Events) != 3 {
		t.Fatal("failure discarded original reply")
	}
	clean(t, store)
}

func TestWorkerProcessRejectsMalformedSequence(t *testing.T) {
	store, x, worker, _ := processExecution(t, "malformed")
	calls := 0
	if _, err := worker(context.Background(), x, func(string, any) error { calls++; return nil }); err == nil || calls != 0 {
		t.Fatalf("accepted malformed worker: %d %v", calls, err)
	}
	clean(t, store)
}

func TestWorkerProcessCancellationReapsGroupAndPreservesPartial(t *testing.T) {
	store, x, worker, spool := processExecution(t, "wait")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := worker(ctx, x, func(kind string, payload any) error {
			if _, err := spool.Append(instant, kind, payload); err != nil {
				return err
			}
			return store.Checkpoint(x.Turn.Reference.ID, spool.Events(), nil)
		})
		done <- err
	}()
	marker := filepath.Join(store.Root, ".moe", "conversation", "agent", "descendant-started")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if body, err := os.ReadFile(marker); err == nil && len(body) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("descendant spawn boundary not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("worker or descendant kept captured pipes alive")
	}
	assertWorkerDescendantStopped(t, marker)
	turn, err := store.Read(x.Turn.Reference.ID)
	if err != nil || len(turn.Events) != 3 || !strings.Contains(string(turn.Events[2].Payload), "original structured reply") {
		t.Fatal("lost partial evidence")
	}
	clean(t, store)
}

func TestWorkerResultRetiresDescendantHoldingItsStreams(t *testing.T) {
	store, x, worker, spool := processExecution(t, "leave-descendant")
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	_, err := worker(ctx, x, func(kind string, payload any) error {
		if _, err := spool.Append(instant, kind, payload); err != nil {
			return err
		}
		return store.Checkpoint(x.Turn.Reference.ID, spool.Events(), nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(store.Root, ".moe", "conversation", "agent", "descendant-started")); err != nil || len(body) == 0 {
		t.Fatal("test missed the descendant path")
	}
	assertWorkerDescendantStopped(t, filepath.Join(store.Root, ".moe", "conversation", "agent", "descendant-started"))
	clean(t, store)
}

func assertWorkerDescendantStopped(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	} // /proc states are a Linux observation
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		end := strings.LastIndex(string(stat), ") ")
		if end < 0 {
			t.Fatalf("malformed descendant stat: %s", stat)
		}
		state := string(stat)[end+2:]
		if strings.HasPrefix(state, "Z ") || strings.HasPrefix(state, "X ") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker descendant %d still runs after teardown: %s", pid, state)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
