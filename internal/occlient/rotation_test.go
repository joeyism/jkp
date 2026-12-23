package occlient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestServiceRotationKeepsBoundSession(t *testing.T) {
	for _, mode := range []string{"read", "list", "lost post", "lost notice", "reply", "missing", "wrong directory", "bad probe", "unchanged", "explicit", "explicit refused"} {
		t.Run(mode, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "service.json")
			posts := 0
			oldReads := 0
			newReads := 0
			items := map[string]bool{}
			write := func(u, p string) {
				b, _ := json.Marshal(Service{URL: u, Password: p, PID: os.Getpid()})
				if err := os.WriteFile(file, b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			session := func(w http.ResponseWriter) {
				if mode == "missing" {
					http.Error(w, "missing", 404)
					return
				}
				dir := "/project"
				if mode == "wrong directory" {
					dir = "/private"
				}
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": "ses_bound", "location": map[string]string{"directory": dir}}})
			}
			s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				newReads++
				_, p, _ := r.BasicAuth()
				if p != "new" {
					http.Error(w, "auth", 401)
					return
				}
				switch r.URL.Path {
				case "/api/info":
					if mode == "bad probe" {
						w.Write([]byte(`{}`))
						return
					}
					w.Write([]byte(`{"version":"2.4.3","pid":1}`))
				case "/api/session/ses_bound":
					session(w)
				case "/api/session":
					w.Write([]byte(`{"data":[{"id":"ses_bound","location":{"directory":"/project"}}]}`))
				case "/api/session/ses_bound/prompt":
					posts++
					var b map[string]string
					json.NewDecoder(r.Body).Decode(&b)
					items[b["id"]] = true
					json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"id": b["id"], "sessionID": "ses_bound", "type": "user"}})
				case "/api/session/ses_bound/synthetic":
					posts++
					var b map[string]any
					json.NewDecoder(r.Body).Decode(&b)
					items[b["id"].(string)] = true
					w.Write([]byte(`{}`))
				case "/api/session/ses_bound/inbox":
					w.Write([]byte(`{"data":[]}`))
				case "/api/session/ses_bound/message":
					w.Write([]byte(`{"data":[{"type":"idle","outcome":"succeeded"},{"type":"assistant","finish":"stop","content":[{"type":"text","text":"ours"}]},{"id":"msg_input","type":"user"}]}`))
				default:
					t.Errorf("unexpected %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer s2.Close()
			s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				oldReads++
				if mode == "reply" && oldReads == 1 {
					w.Write([]byte(`{"data":[{"id":"msg_input"}]}`))
					return
				}
				if mode == "lost post" || mode == "lost notice" {
					posts++
					var b map[string]any
					json.NewDecoder(r.Body).Decode(&b)
					items[b["id"].(string)] = true
					write(s2.URL, "new")
					conn, _, _ := w.(http.Hijacker).Hijack()
					conn.Close()
					return
				}
				if mode != "unchanged" {
					write(s2.URL, "new")
				}
				http.Error(w, "expired", 401)
			}))
			defer s1.Close()
			write(s1.URL, "old")
			c := Client{BaseURL: s1.URL, Password: "old", Version: APIV2, ServiceFile: file, SessionID: "ses_bound", Directory: "/project"}
			if mode == "explicit" || mode == "explicit refused" {
				c.ServiceFile = ""
			}
			if mode == "explicit refused" {
				s1.Close()
				write(s2.URL, "new")
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var err error
			switch mode {
			case "lost post":
				_, err = c.QueuePrompt(ctx, "ses_bound", "ep", "ev", "request")
			case "lost notice":
				err = c.QueueNotice(ctx, "ses_bound", "ep", "notice")
			case "reply":
				var text string
				text, err = c.AwaitV2Reply(ctx, "ses_bound", "msg_input", 1)
				if err == nil && text != "ours" {
					t.Fatalf("reply=%q", text)
				}
			case "list":
				_, err = c.ListSessions(ctx, "/project")
			default:
				_, err = c.GetSession(ctx, "ses_bound")
			}
			bad := mode == "missing" || mode == "wrong directory" || mode == "bad probe" || mode == "unchanged" || mode == "explicit" || mode == "explicit refused"
			if (err != nil) != bad {
				t.Fatalf("err=%v expected failure=%v", err, bad)
			}
			if (mode == "lost post" || mode == "lost notice") && (posts != 2 || len(items) != 1) {
				t.Fatalf("posts=%d logical items=%d", posts, len(items))
			}
			if !bad && c.BaseURL != s2.URL {
				t.Fatal("did not rotate")
			}
			if (mode == "unchanged" || mode == "explicit") && oldReads != 1 {
				t.Fatalf("retried permanent auth failure %d times", oldReads)
			}
			if (mode == "explicit" || mode == "explicit refused") && newReads != 0 {
				t.Fatal("explicit binding accessed replacement service")
			}
		})
	}
}
