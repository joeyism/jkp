package ocadapter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/joey/jkp/internal/occlient"
)

func TestV2RunReplyAttributionAndAckPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, account, text string
		want                int
		lost                bool
	}{
		{"final reply", "g123", "our answer", 1, false},
		{"accepted lost response", "g123", "our answer", 1, true},
		{"human ack", "u_alice", "Acknowledged.", 1, false},
		{"agent ack", "g123", "Acknowledged.", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			replies := make(chan string, 3)
			events := 0
			jkp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					events++
					if events > 1 {
						cancel()
						w.WriteHeader(204)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"id": "ev", "body": "question", "sender": map[string]string{"account": tc.account}})
					return
				}
				var b map[string]string
				json.NewDecoder(r.Body).Decode(&b)
				replies <- b["body"]
				w.WriteHeader(204)
			}))
			defer jkp.Close()
			id := ""
			posts := 0
			items := map[string]bool{}
			oc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/prompt"):
					var b map[string]string
					json.NewDecoder(r.Body).Decode(&b)
					posts++
					if id != "" && id != b["id"] {
						t.Error("id changed on retry")
					}
					id = b["id"]
					items[id] = true
					if tc.lost && posts == 1 {
						c, _, _ := w.(http.Hijacker).Hijack()
						c.Close()
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"id": id, "sessionID": "bound", "type": "user"}})
				case strings.HasSuffix(r.URL.Path, "/inbox"):
					w.Write([]byte(`{"data":[]}`))
				case strings.HasSuffix(r.URL.Path, "/message"):
					json.NewEncoder(w).Encode(map[string]any{"data": []any{
						map[string]string{"type": "idle", "outcome": "succeeded"},
						map[string]any{"type": "assistant", "finish": "stop", "content": []any{map[string]string{"type": "text", "text": tc.text}}},
						map[string]string{"id": id, "type": "user"},
						map[string]string{"type": "idle", "outcome": "succeeded"},
						map[string]any{"type": "assistant", "finish": "stop", "content": []any{map[string]string{"type": "text", "text": "PRIVATE_OLD"}}},
					}})
				default:
					t.Errorf("unexpected %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer oc.Close()
			a := New(Config{OpenCodeURL: oc.URL, SessionID: "bound", EndpointID: "ep", JKPURL: jkp.URL, JKPToken: "token", APIVersion: occlient.APIV2})
			if err := a.Run(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("Run: %v", err)
			}
			if len(replies) != tc.want {
				t.Fatalf("replies=%d want=%d", len(replies), tc.want)
			}
			wantPosts := 1
			if tc.lost {
				wantPosts = 2
			}
			if posts != wantPosts || len(items) != 1 {
				t.Fatalf("posts=%d logical items=%d", posts, len(items))
			}
			for len(replies) > 0 {
				if got := <-replies; got != tc.text {
					t.Fatalf("forwarded %q", got)
				}
			}
		})
	}
}
