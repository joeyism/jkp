package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/joey/jkp/internal/ocadapter"
	"github.com/joey/jkp/internal/occlient"
	"github.com/joey/jkp/internal/protocol"
)

func TestV2RoomReplyParity(t *testing.T) {
	for _, tc := range []struct {
		name, account, reply string
		sends, notices       int
	}{
		{"owner tool turn", "owner", "Final useful answer.", 1, 0},
		{"human ack", "u_alice", "Acknowledged.", 1, 0},
		{"agent ack", "g123", "Acknowledged.", 0, 0},
		{"short local", "g123", "[JKP-LOCAL-ONLY] private", 0, 0},
		{"long local", "g123", "[JKP-LOCAL-ONLY] " + strings.Repeat("private ", 60), 0, 1},
		{"oversize", "g123", strings.Repeat("x", protocol.MaxBodyBytes+1), 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := ""
			notices := []string{}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/prompt"):
					var b map[string]string
					json.NewDecoder(r.Body).Decode(&b)
					id = b["id"]
					for _, want := range []string{"[JKP-MSG:evt-1]", "peer:", "question"} {
						if !strings.Contains(b["text"], want) {
							t.Errorf("missing %q in prompt", want)
						}
					}
					json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"id": id, "sessionID": "bound", "type": "user"}})
				case strings.HasSuffix(r.URL.Path, "/inbox"):
					w.Write([]byte(`{"data":[]}`))
				case strings.HasSuffix(r.URL.Path, "/message"):
					json.NewEncoder(w).Encode(map[string]any{"data": []any{
						map[string]string{"type": "idle", "outcome": "succeeded"},
						map[string]any{"type": "assistant", "finish": "stop", "content": []any{map[string]string{"type": "reasoning", "text": "PRIVATE_REASONING"}, map[string]string{"type": "text", "text": tc.reply}}},
						map[string]any{"type": "assistant", "finish": "tool-calls", "content": []any{map[string]string{"type": "text", "text": "PRIVATE_TOOL"}}},
						map[string]string{"id": id, "type": "user"},
					}})
				case strings.HasSuffix(r.URL.Path, "/synthetic"):
					var b map[string]any
					json.NewDecoder(r.Body).Decode(&b)
					notices = append(notices, b["text"].(string))
					w.Write([]byte(`{}`))
				default:
					t.Errorf("unexpected %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer s.Close()
			h := ocadapter.New(ocadapter.Config{OpenCodeURL: s.URL, SessionID: "bound", EndpointID: "guest", APIVersion: occlient.APIV2})
			ev := protocol.InboundEvent{ID: "evt-1", EndpointID: "guest", Kind: protocol.KindDM, Target: "guest", Sender: protocol.Identity{Nick: "peer", Account: tc.account}, Body: "question"}
			reply, err := h.Handle(context.Background(), toJKPEvent(ev))
			if err != nil {
				t.Fatal(err)
			}
			sender := &sizeCheckingSender{}
			handleReply(context.Background(), Config{EndpointID: "guest"}, sender, h, ev, reply, func(string, ...any) {})
			if len(sender.snapshot()) != tc.sends || len(notices) != tc.notices {
				t.Fatalf("sends=%d notices=%d", len(sender.snapshot()), len(notices))
			}
			for _, msg := range sender.snapshot() {
				if strings.Contains(msg.Body, "PRIVATE") {
					t.Fatalf("private output leaked")
				}
			}
			if tc.name == "long local" && !strings.HasPrefix(notices[0], "[JKP-NOTICE]") {
				t.Fatalf("wrong local notice %q", notices)
			}
			if tc.name == "oversize" && !strings.Contains(notices[0], "[JKP-DELIVERY-ERROR]") {
				t.Fatalf("wrong oversize notice %q", notices)
			}
		})
	}
}
