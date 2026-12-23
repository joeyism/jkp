package host

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeIRCLoopback(t *testing.T) {
	for _, mode := range []string{"eof", "silent", "multiline"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := listener.Accept()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if mode == "eof" {
					return
				}
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				rd := bufio.NewReader(conn)
				line, err := rd.ReadString('\n')
				if err != nil || line != "CAP LS 302\r\n" {
					t.Errorf("probe request = %q, %v", line, err)
					return
				}
				if mode == "silent" {
					_, _ = io.Copy(io.Discard, rd)
					return
				}
				_, err = io.WriteString(conn, ":ergo.test CAP * LS * :account-tag\r\n:ergo.test CAP * LS :multi-prefix sasl=PLAIN,EXTERNAL\r\n")
				if err != nil {
					t.Error(err)
					return
				}
				line, err = rd.ReadString('\n')
				if err != nil || line != "QUIT\r\n" {
					t.Errorf("probe quit = %q, %v", line, err)
				}
			}()
			timeout := time.Second
			if mode == "silent" {
				timeout = 50 * time.Millisecond
			}
			err = probeIRCLoopback(listener.Addr().String(), timeout)
			if mode == "multiline" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("probe accepted a server that is not IRC-ready")
			} else if mode == "silent" && !strings.Contains(err.Error(), "timeout") {
				t.Fatalf("silent probe error = %v, want timeout", err)
			}
			<-done
		})
	}
}

func TestWaitForErgoRetriesProbe(t *testing.T) {
	attempts, sleeps := 0, 0
	err := waitForErgo(func() error {
		attempts++
		if attempts < 4 {
			return errors.New("waiting for CAP containing sasl: EOF")
		}
		return nil
	}, func(delay time.Duration) {
		sleeps++
		if delay != 250*time.Millisecond {
			t.Errorf("poll delay = %v, want 250ms", delay)
		}
	})
	if err != nil || attempts != 4 || sleeps != 3 {
		t.Fatalf("waitForErgo = %v, attempts=%d sleeps=%d", err, attempts, sleeps)
	}
}

func TestProductionEntrypointFailsClosedAndHasHardenedMode(t *testing.T) {
	if bytes.Contains(ergoEntrypoint, []byte("jkp-test-oper-pw")) {
		t.Fatal("production entrypoint contains the test operator password")
	}
	for _, want := range []string{"/run/secrets/jkp_oper_pw", ".jkp-hardened", "require-sasl", "operator-only-creation", "proxy: true", "force-nick-equals-account", `"127.0.0.1:6667":|":6667":`} {
		if !bytes.Contains(ergoEntrypoint, []byte(want)) {
			t.Errorf("production entrypoint missing %q", want)
		}
	}
}

func TestEnsureErgoRunsEmbeddedServerWithoutCompose(t *testing.T) {
	cacheDir := t.TempDir()
	var calls [][]string
	run := func(args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if args[0] == "ps" {
			return nil, nil
		}
		return nil, nil
	}
	if err := ensureErgoWith(cacheDir, run, func() error { return nil }, func(time.Duration) {}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[1][0] != "run" {
		t.Fatalf("docker calls = %#v, want status check then docker run", calls)
	}
	joined := strings.Join(calls[1], " ")
	for _, want := range []string{"--name jkp-ergo", "ghcr.io/ergochat/ergo:stable", "127.0.0.1:6667:6667", "0.0.0.0:6697:6697", "127.0.0.1:6698:6698", "jkp-ergo-data:/ircd", "/setup/entrypoint.sh", "ergo-oper.key"} {
		if !strings.Contains(joined, want) {
			t.Errorf("docker run args %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "compose") {
		t.Fatalf("docker run must not depend on compose: %q", joined)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "entrypoint.sh")); err != nil {
		t.Fatalf("embedded entrypoint not materialized: %v", err)
	}
}

func TestEnsureErgoBindsTLSOnlyToRequestedInterface(t *testing.T) {
	var runArgs []string
	run := func(args ...string) ([]byte, error) {
		if args[0] == "run" {
			runArgs = append([]string(nil), args...)
		}
		if args[0] == "ps" {
			return nil, nil
		}
		return nil, nil
	}
	if err := ensureErgoWithBind(t.TempDir(), "192.168.1.20", run, func() error { return nil }, func(time.Duration) {}); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(runArgs, " ")
	if !strings.Contains(joined, "192.168.1.20:6697:6697") || strings.Contains(joined, "0.0.0.0:6697:6697") || !strings.Contains(joined, "127.0.0.1:6698:6698") {
		t.Fatalf("TLS exposure bindings = %s", joined)
	}
}

func TestEnsureErgoRejectsNonIPBindAddress(t *testing.T) {
	err := ensureErgoWithBind(t.TempDir(), "public.example.com", func(...string) ([]byte, error) { return nil, nil }, func() error { return nil }, func(time.Duration) {})
	if err == nil || !strings.Contains(err.Error(), "invalid Ergo TLS bind address") {
		t.Fatalf("error = %v", err)
	}
}

func TestEnsureErgoStartsExistingStoppedContainer(t *testing.T) {
	var calls [][]string
	run := func(args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if args[0] == "ps" {
			return []byte("exited\n"), nil
		}
		if args[0] == "inspect" {
			return []byte("v2:0.0.0.0"), nil
		}
		return nil, nil
	}
	if err := ensureErgoWith(t.TempDir(), run, func() error { return nil }, func(time.Duration) {}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 || strings.Join(calls[2], " ") != "start jkp-ergo" {
		t.Fatalf("docker calls = %#v, want status, inspect, then docker start", calls)
	}
}
