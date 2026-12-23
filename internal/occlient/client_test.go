package occlient_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/joey/jkp/internal/occlient"
)

func TestDecodeLimitedJSON(t *testing.T) {
	for _, tt := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "within limit", body: `{"text":"ok"}`},
		{name: "exact limit", body: `{"text":"` + strings.Repeat("x", 53) + `"}`},
		{name: "over limit", body: `{"text":"` + strings.Repeat("x", 100) + `"}`, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var dst map[string]string
			err := occlient.DecodeLimitedJSONForTest(strings.NewReader(tt.body), 64, &dst)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "exceeded") || !strings.Contains(err.Error(), "64-byte limit") || strings.Contains(err.Error(), "unexpected EOF") {
					t.Fatalf("expected clear size-limit error, got %v", err)
				}
			} else if err != nil || dst["text"] == "" {
				t.Fatalf("decode = %#v, %v", dst, err)
			}
		})
	}
}

func TestProbeOpenCodeAPI(t *testing.T) {
	tests := []struct {
		name       string
		handler    http.HandlerFunc
		want       occlient.APIVersion
		wantErr    bool
		wantHealth bool
	}{
		{
			name: "V2 info response",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/info" {
					_ = json.NewEncoder(w).Encode(map[string]any{"version": "2.4.3", "pid": 1, "urls": []string{}, "paths": map[string]string{"tmp": "/tmp"}})
					return
				}
				http.NotFound(w, r)
			},
			want: occlient.APIV2,
		},
		{
			name: "V1 requires positive health response",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/info" {
					http.NotFound(w, r)
					return
				}
				if r.URL.Path == "/global/health" {
					_ = json.NewEncoder(w).Encode(map[string]bool{"healthy": true})
					return
				}
				http.NotFound(w, r)
			},
			want:       occlient.APIV1,
			wantHealth: true,
		},
		{
			name: "V1 path response identifies older servers without health",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/info" || r.URL.Path == "/global/health" {
					http.NotFound(w, r)
					return
				}
				if r.URL.Path == "/path" {
					_ = json.NewEncoder(w).Encode(map[string]string{"directory": "/work", "worktree": "/work"})
					return
				}
				http.NotFound(w, r)
			},
			want:       occlient.APIV1,
			wantHealth: true,
		},
		{
			name: "invalid urls are not identity",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"version":"2.4.3","urls":"not a URL list"}`))
			},
			wantErr: true,
		},
		{
			name: "unrelated JSON version is not identity",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"version":"1.0"}`))
			},
			wantErr: true,
		},
		{
			name: "UI fallback is not a server version",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<html>not an API</html>"))
			},
			wantErr: true,
		},
		{
			name: "unauthorized does not fall back",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/info" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				t.Errorf("unexpected fallback request %s", r.URL.Path)
				http.NotFound(w, r)
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotHealth bool
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("probe made a write: %s", r.Method)
				}
				if r.URL.Path == "/global/health" {
					gotHealth = true
				}
				tt.handler(w, r)
			})
			server := httptest.NewServer(handler)
			defer server.Close()

			version, err := occlient.Probe(server.URL, "opencode", "secret", server.Client())
			if (err != nil) != tt.wantErr {
				t.Fatalf("Probe error = %v, wantErr %t", err, tt.wantErr)
			}
			if err == nil && version != tt.want {
				t.Fatalf("Probe version = %v, want %v", version, tt.want)
			}
			if gotHealth != tt.wantHealth {
				t.Fatalf("V1 health requested = %t, want %t", gotHealth, tt.wantHealth)
			}
		})
	}
}

func TestListSessionsUsesVersionSpecificResponsesAndFollowsPages(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/api/session":
			if r.URL.Query().Get("cursor") == "" && (r.URL.Query().Get("parentID") != "null" || r.URL.Query().Get("archived") != "false") {
				t.Errorf("V2 session filters = %s, want root, unarchived", r.URL.RawQuery)
			}
			if r.URL.Query().Get("cursor") == "" && r.URL.Query().Get("directory") != "/work" {
				t.Errorf("directory = %q, want /work", r.URL.Query().Get("directory"))
			}
			switch r.URL.Query().Get("cursor") {
			case "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []any{map[string]any{
						"id": "ses_new", "time": map[string]any{"updated": 200},
						"location": map[string]string{"directory": "/work"},
					}},
					"cursor": map[string]any{"next": "page-2"},
				})
			case "page-2":
				if len(r.URL.Query()) != 1 {
					t.Errorf("opaque cursor repeated filters/order: %s", r.URL.RawQuery)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []any{map[string]any{
						"id": "ses_old", "time": map[string]any{"updated": 100},
						"location": map[string]string{"directory": "/work"},
					}},
					"cursor": map[string]any{"next": nil},
				})
			default:
				t.Errorf("unexpected cursor %q", r.URL.Query().Get("cursor"))
				http.Error(w, "unexpected cursor", http.StatusBadRequest)
			}
		case "/session":
			if r.URL.Query().Get("directory") != "/work" {
				t.Errorf("V1 directory = %q, want /work", r.URL.Query().Get("directory"))
			}
			_ = json.NewEncoder(w).Encode([]any{map[string]any{
				"id": "ses_v1", "time": map[string]any{"updated": 300},
				"directory": "/work",
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for _, version := range []occlient.APIVersion{occlient.APIV2, occlient.APIV1} {
		t.Run(version.String(), func(t *testing.T) {
			client := occlient.Client{BaseURL: server.URL, Version: version, HTTP: server.Client()}
			sessions, err := client.ListSessions(context.Background(), "/work")
			if err != nil {
				t.Fatal(err)
			}
			if len(sessions) == 0 {
				t.Fatal("expected sessions")
			}
			if version == occlient.APIV2 && (len(sessions) != 2 || sessions[0].ID != "ses_new" || sessions[1].ID != "ses_old") {
				t.Fatalf("V2 sessions = %#v", sessions)
			}
			if version == occlient.APIV1 && (len(sessions) != 1 || sessions[0].ID != "ses_v1") {
				t.Fatalf("V1 sessions = %#v", sessions)
			}
		})
	}
	if calls != 3 {
		t.Fatalf("request count = %d, want V2 two pages + V1 one request", calls)
	}
}

func TestProbeOpenCodeAPITransport(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := occlient.ProbeContext(ctx, "http://127.0.0.1:1", "", "", nil); err == nil {
		t.Fatal("canceled probe succeeded")
	}
	if _, err := occlient.Probe("http://127.0.0.1:1", "", "", nil); err == nil {
		t.Fatal("unreachable probe succeeded")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	if _, err := occlient.Probe(server.URL, "", "", &http.Client{Timeout: 10 * time.Millisecond}); err == nil {
		t.Fatal("timed out probe succeeded")
	}
}

func TestBindExactSessionRejectsArchivedAndChild(t *testing.T) {
	for _, record := range []string{
		`{"id":"ses_exact","time":{"archived":123},"location":{"directory":"/work"}}`,
		`{"id":"ses_exact","parentID":"ses_parent","location":{"directory":"/work"}}`,
	} {
		t.Run(record, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"data":` + record + `}`))
			}))
			defer s.Close()
			c := occlient.Client{BaseURL: s.URL, Version: occlient.APIV2}
			if _, err := c.GetSession(context.Background(), "ses_exact"); err == nil {
				t.Fatal("ineligible exact session accepted")
			}
		})
	}
}

func TestGetSessionNormalizesV2Location(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session/ses_exact" {
			t.Errorf("path = %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"id": "ses_exact", "time": map[string]any{"updated": 42},
			"location": map[string]string{"directory": "/work"},
		}})
	}))
	defer server.Close()
	client := occlient.Client{BaseURL: server.URL, Version: occlient.APIV2, HTTP: server.Client()}
	session, err := client.GetSession(context.Background(), "ses_exact")
	if err != nil {
		t.Fatal(err)
	}
	if session.ID != "ses_exact" || session.Directory != "/work" || session.Updated != 42 {
		t.Fatalf("session = %#v", session)
	}
}
