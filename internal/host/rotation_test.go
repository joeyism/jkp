package host

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/joey/jkp/internal/control"
)

func TestServiceRotationReusableHost(t *testing.T) {
	for _, v1 := range []bool{false, true} {
		t.Run(map[bool]string{false: "same session on new endpoint", true: "reject replacement V1"}[v1], func(t *testing.T) {
			dir := t.TempDir()
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, p, _ := r.BasicAuth()
				if p != "rotated" {
					http.Error(w, "auth", 401)
					return
				}
				switch r.URL.Path {
				case "/api/info":
					if v1 {
						http.NotFound(w, r)
						return
					}
					w.Write([]byte(`{"version":"2.4.3","pid":1}`))
				case "/global/health":
					w.Write([]byte(`{"healthy":true}`))
				case "/api/session/exact":
					json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "exact", "location": map[string]string{"directory": dir}}})
				case "/path":
					json.NewEncoder(w).Encode(map[string]string{"directory": dir})
				case "/session/exact":
					json.NewEncoder(w).Encode(map[string]string{"id": "exact", "directory": dir})
				default:
					http.NotFound(w, r)
				}
			}))
			defer s.Close()
			file := filepath.Join(t.TempDir(), "service.json")
			b, _ := json.Marshal(map[string]any{"url": s.URL, "password": "rotated", "pid": os.Getpid()})
			os.WriteFile(file, b, 0600)
			err := validateReusableHostBindingForPane(control.Info{OpenCodeURL: "http://127.0.0.1:1", SessionID: "exact", OpenCodeServiceFile: file}, s.URL, "exact", dir, "old")
			if (err != nil) != v1 {
				t.Fatalf("err=%v v1=%v", err, v1)
			}
		})
	}
}
