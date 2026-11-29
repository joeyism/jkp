package tailscale

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestStatusReturnsMagicDNSName(t *testing.T) {
	r := &Client{Run: func(args ...string) ([]byte, error) {
		if !reflect.DeepEqual(args, []string{"status", "--json"}) {
			t.Fatalf("args=%v", args)
		}
		return []byte(`{"BackendState":"Running","Self":{"DNSName":"node.tail123.ts.net."}}`), nil
	}}
	got, err := r.Status()
	if err != nil || got != "node.tail123.ts.net" {
		t.Fatalf("Status() = %q, %v", got, err)
	}
}

func TestStatusStartsMacAppWhenDaemonIsDown(t *testing.T) {
	statusCalls, appStarted := 0, false
	c := &Client{
		Run: func(args ...string) ([]byte, error) {
			statusCalls++
			if statusCalls == 1 {
				return nil, errors.New("daemon unavailable")
			}
			return []byte(`{"BackendState":"Running","Self":{"DNSName":"node.tail.ts.net."}}`), nil
		},
		StartApp: func() error { appStarted = true; return nil },
		Sleep:    func(time.Duration) {},
	}
	name, err := c.Status()
	if err != nil || name != "node.tail.ts.net" || !appStarted {
		t.Fatalf("Status=%q err=%v appStarted=%v", name, err, appStarted)
	}
}

func TestStatusRunsUpWhenStopped(t *testing.T) {
	var calls [][]string
	statusCalls := 0
	c := &Client{Run: func(args ...string) ([]byte, error) {
		calls = append(calls, args)
		if args[0] == "status" {
			statusCalls++
			state := "Running"
			if statusCalls == 1 {
				state = "Stopped"
			}
			return []byte(`{"BackendState":"` + state + `","Self":{"DNSName":"node.tail.ts.net"}}`), nil
		}
		if args[0] == "up" {
			return []byte(`{"BackendState":"Running"}`), nil
		}
		return nil, errors.New("unexpected tailscale command")
	}, Sleep: func(time.Duration) {}}
	_, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) < 3 || !reflect.DeepEqual(calls[1], []string{"up", "--json"}) {
		t.Fatalf("calls=%v", calls)
	}
}

func TestStatusSurfacesLoginURL(t *testing.T) {
	loginURL := "https://login.tailscale.com/a/abc123"
	c := &Client{Run: func(args ...string) ([]byte, error) {
		if args[0] == "status" {
			return []byte(`{"BackendState":"NeedsLogin"}`), nil
		}
		return []byte(`{"BackendState":"NeedsLogin","AuthURL":"` + loginURL + `"}`), nil
	}, Sleep: func(time.Duration) {}}
	if _, err := c.Status(); err == nil || !strings.Contains(err.Error(), loginURL) {
		t.Fatalf("Status error=%v", err)
	}
}

func TestStatusRunsUpWhenAppLaunchFailsAndSurfacesAuthURL(t *testing.T) {
	loginURL := "https://login.tailscale.com/a/first-login"
	c := &Client{
		Run: func(args ...string) ([]byte, error) {
			if args[0] == "status" {
				return nil, errors.New("daemon unavailable")
			}
			return []byte(`{"BackendState":"NeedsLogin","AuthURL":"` + loginURL + `"}`), nil
		},
		StartApp: func() error { return errors.New("app unavailable") },
	}
	if _, err := c.Status(); err == nil || !strings.Contains(err.Error(), loginURL) {
		t.Fatalf("Status error=%v", err)
	}
}

func TestFunnelUsesTLSForwarding(t *testing.T) {
	var calls [][]string
	c := &Client{Run: func(args ...string) ([]byte, error) { calls = append(calls, args); return nil, nil }}
	if err := c.Funnel(8443, 6698); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"funnel", "--bg", "--yes", "--tls-terminated-tcp=8443", "--proxy-protocol=2", "tcp://127.0.0.1:6698"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %#v", calls)
	}
}

func TestFunnelRejectsUnsupportedPortWithoutRunningCLI(t *testing.T) {
	c := &Client{Run: func(...string) ([]byte, error) { t.Fatal("unexpected command"); return nil, errors.New("unexpected") }}
	if err := c.Funnel(6697, 6698); err == nil {
		t.Fatal("expected unsupported port error")
	}
}
