package push

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
)

func TestHeadlessRemoteGitAuthentication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("askpass recorder uses a Unix shell")
	}
	gittest.RequireHTTPSTransport(t)
	clone := gittest.InitSeeded(t)
	const branch = "moe/auth-test"
	gittest.Run(t, clone, "branch", branch)
	var challenges, authenticated atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		if user == "test-user" && password == "test-password" {
			authenticated.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		challenges.Add(1)
		w.Header().Set("WWW-Authenticate", "Basic realm=moe-test")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	gittest.Run(t, clone, "remote", "add", "origin", server.URL)
	t.Setenv("NO_PROXY", "127.0.0.1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	dir := t.TempDir()
	askpass := filepath.Join(dir, "askpass")
	if err := os.WriteFile(askpass, []byte(`#!/bin/sh
echo invoked >> "$MOE_TEST_ASKPASS_LOG"
case "$1" in
  Username*) echo test-user ;;
  Password*) echo test-password ;;
  *) exit 1 ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}

	bounded := RemoteGit{Timeout: 10 * time.Second}
	for _, source := range []string{"GIT_ASKPASS", "SSH_ASKPASS", "core.askPass"} {
		t.Run(source, func(t *testing.T) {
			// An unset higher-priority variable is essential when testing
			// either Git fallback. An empty one would already mask it.
			for _, key := range []string{"GIT_ASKPASS", "SSH_ASKPASS"} {
				t.Setenv(key, "")
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
			if source == "core.askPass" {
				gittest.Run(t, clone, "config", "core.askPass", askpass)
				t.Cleanup(func() { gittest.Run(t, clone, "config", "--unset", "core.askPass") })
			} else {
				t.Setenv(source, askpass)
			}

			// A foreground command proves this particular setup can really
			// execute the helper and send its replies.
			logPath := filepath.Join(t.TempDir(), "calls")
			t.Setenv("MOE_TEST_ASKPASS_LOG", logPath)
			before := authenticated.Load()
			_, _ = (RemoteGit{}).FetchRegisteredDefault(clone, server.URL, "main")
			if authenticated.Load() == before {
				t.Fatal("foreground Git did not authenticate with configured askpass")
			}
			if _, err := os.Stat(logPath); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name string
				call func() error
			}{
				{"fetch origin main (rebase hook)", func() error {
					return bounded.EnsureRebasedOntoDefault(clone, branch, "main", io.Discard)
				}},
				{"fetch origin main (advance probe)", func() error {
					_, err := bounded.DefaultAdvanced(clone, branch, "main")
					return err
				}},
				{"fetch registered default", func() error {
					_, err := bounded.FetchRegisteredDefault(clone, server.URL, "main")
					return err
				}},
				{"ls-remote --heads origin " + branch, func() error {
					_, err := bounded.OriginHasBranch(clone, branch)
					return err
				}},
				{"push -u origin " + branch, func() error {
					return bounded.PushBranch(clone, branch, server.URL, false, io.Discard, io.Discard)
				}},
				{"push origin " + branch + ":main", func() error {
					return bounded.FastForwardToDefault(clone, branch, "main", io.Discard, io.Discard)
				}},
				{"push origin --delete " + branch, func() error {
					return bounded.DeleteRemoteBranch(clone, branch, io.Discard, io.Discard)
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					logPath := filepath.Join(t.TempDir(), "calls")
					t.Setenv("MOE_TEST_ASKPASS_LOG", logPath)
					challenged, auth := challenges.Load(), authenticated.Load()
					err := tc.call()
					if challenges.Load() == challenged {
						t.Fatalf("Git never reached the Basic challenge: %v", err)
					}
					if _, err := os.Stat(logPath); !os.IsNotExist(err) || authenticated.Load() != auth {
						t.Errorf("bounded Git invoked askpass or sent its credentials, marker stat = %v", err)
					}
				})
			}
		})
	}

	t.Run("stored credentials", func(t *testing.T) {
		t.Setenv("GIT_ASKPASS", askpass)
		logPath := filepath.Join(t.TempDir(), "calls")
		t.Setenv("MOE_TEST_ASKPASS_LOG", logPath)
		store := filepath.Join(dir, "credentials")
		credentials := strings.Replace(server.URL, "http://", "http://test-user:test-password@", 1) + "\n"
		if err := os.WriteFile(store, []byte(credentials), 0o600); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, clone, "config", "credential.helper", "store --file="+store)
		before := authenticated.Load()
		var stderr bytes.Buffer
		err := bounded.PushBranch(clone, branch, server.URL, false, io.Discard, &stderr)
		if authenticated.Load() == before || !strings.Contains(stderr.String(), "403") {
			t.Fatalf("bounded Git did not reuse stored credentials: %v\n%s", err, &stderr)
		}
		if _, err := os.Stat(logPath); !os.IsNotExist(err) {
			t.Errorf("bounded Git ran askpass with stored credentials, marker stat = %v", err)
		}
	})
}
