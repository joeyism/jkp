package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joey/jkp/internal/control"
)

func TestAgentExplicitV2SessionAllowsDifferentDirectory(t *testing.T) {
	lookups := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			w.Write([]byte(`{"version":"2.4.3","pid":1}`))
		case "/api/session/exact":
			lookups++
			w.Write([]byte(`{"data":{"id":"exact","location":{"directory":"/another/project"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	c := New(nil, &bytes.Buffer{}, &bytes.Buffer{})
	c.Env = func(string) string { return "" }
	// A refused loopback IRC endpoint stops the command after binding validation.
	err := c.agent([]string{"--name", "guest", "--harness", "opencode", "--oc-url", s.URL, "--oc-session", "exact", "--irc-password", "unused", "--irc-host", "127.0.0.1", "--irc-port", "1"})
	if err != nil && strings.Contains(err.Error(), "not for") {
		t.Fatalf("explicit binding incorrectly enforces cwd: %v", err)
	}
	if lookups != 1 {
		t.Fatalf("exact-session verification did not run: lookups=%d err=%v", lookups, err)
	}
}

func TestServiceRotationSayAndLog(t *testing.T) {
	file := filepath.Join(t.TempDir(), "service.json")
	data, _ := json.Marshal(map[string]any{"url": "http://127.0.0.1:43210", "password": "rotated", "pid": os.Getpid()})
	os.WriteFile(file, data, 0600)
	info := control.Info{OpenCodeURL: "http://127.0.0.1:12345", OpenCodeServiceFile: file, SessionID: "exact"}
	u, p, err := controlOpenCodeConnection(info, func(string) string { return "" })
	if err != nil || u != "http://127.0.0.1:43210" || p != "rotated" {
		t.Fatalf("url=%s password resolved=%v err=%v", u, p == "rotated", err)
	}
	got, err := chooseSayAgentForPane([]control.Info{info}, "", "http://127.0.0.1:43210", nil)
	if err != nil || got.SessionID != "exact" {
		t.Fatalf("%+v %v", got, err)
	}
}
