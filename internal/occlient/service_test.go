package occlient_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/joey/jkp/internal/occlient"
)

func TestServiceRegistration(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	getenv := func(k string) string { return env[k] }
	want := filepath.Join(home, ".local", "state", "opencode", "service.json")
	if got := occlient.ServiceFile(getenv); got != want {
		t.Fatalf("path %s != %s", got, want)
	}
	env["XDG_STATE_HOME"] = t.TempDir()
	want = filepath.Join(env["XDG_STATE_HOME"], "opencode", "service.json")
	if got := occlient.ServiceFile(getenv); got != want {
		t.Fatal(got)
	}
	env["JKP_OC_SERVICE_FILE"] = filepath.Join(t.TempDir(), "private.json")
	if got := occlient.ServiceFile(getenv); got != env["JKP_OC_SERVICE_FILE"] {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		name, url, pass string
		pid             int
		ok              bool
	}{
		{"valid", "http://127.0.0.1:4096", "secret", os.Getpid(), true},
		{"IPv6", "http://[::1]:4096", "secret", os.Getpid(), true},
		{"remote", "http://example.org:4096", "secret", os.Getpid(), false},
		{"https", "https://localhost:4096", "secret", os.Getpid(), false},
		{"userinfo", "http://user:pass@localhost:4096", "secret", os.Getpid(), false},
		{"empty password", "http://localhost:4096", "", os.Getpid(), false},
		{"dead", "http://localhost:4096", "secret", 2147483647, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, _ := json.Marshal(map[string]any{"url": tc.url, "password": tc.pass, "pid": tc.pid})
			path := env["JKP_OC_SERVICE_FILE"]
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			_, err := occlient.LoadService(path)
			if (err == nil) != tc.ok {
				t.Fatalf("LoadService: %v", err)
			}
		})
	}
	for _, data := range []string{"{", "{}"} {
		if err := os.WriteFile(env["JKP_OC_SERVICE_FILE"], []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := occlient.LoadService(env["JKP_OC_SERVICE_FILE"]); err == nil {
			t.Fatal("malformed registration accepted")
		}
	}
	if _, err := occlient.LoadService(filepath.Join(home, "missing")); err == nil {
		t.Fatal("missing registration accepted")
	}
}

func TestProbeNeverFollowsCredentialRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect target was requested")
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer source.Close()
	if _, err := occlient.Probe(source.URL, "opencode", "secret", source.Client()); err == nil {
		t.Fatal("redirect accepted")
	}
}
