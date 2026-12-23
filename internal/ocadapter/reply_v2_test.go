package ocadapter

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

func TestAwaitV2Reply(t *testing.T) {
	user := `{"id":"msg_ours","type":"user","text":"request"}`
	final := `{"type":"assistant","finish":"stop","content":[{"type":"reasoning","text":"PRIVATE_REASONING"},{"type":"text","text":"our answer"},{"type":"tool","text":"PRIVATE_TOOL"}]}`
	idle := `{"type":"idle","outcome":"succeeded"}`
	for _, tc := range []struct {
		name, between, ending string
		wantErr               bool
	}{
		{"tool streaming final", `{"type":"assistant","finish":"tool-calls","content":[{"type":"text","text":"PRIVATE_TOOL"}]},{"type":"assistant","finish":"","content":[{"type":"text","text":"PRIVATE_PARTIAL"}]},` + final, idle, false},
		{"failed", final, `{"type":"idle","outcome":"failed"}`, true},
		{"interrupted", final, `{"type":"idle","outcome":"interrupted"}`, true},
		{"model error", `{"type":"assistant","finish":"stop","error":{"message":"bad"},"content":[{"type":"text","text":"our answer"}]}`, idle, true},
		{"empty", `{"type":"assistant","finish":"stop","content":[]}`, idle, true},
		{"steered user", `{"type":"user","text":"PRIVATE_LOCAL"},` + final, idle, true},
		{"steered synthetic", `{"type":"synthetic","text":"PRIVATE_LOCAL"},` + final, idle, true},
		{"later turn", final, idle + `,{"type":"user","text":"PRIVATE_LOCAL"},{"type":"assistant","finish":"stop","content":[{"type":"text","text":"PRIVATE_LATER"}]},` + idle, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The API returns descending chronological order.
			var messages []json.RawMessage
			json.Unmarshal([]byte("["+user+","+tc.between+","+tc.ending+"]"), &messages)
			for l, r := 0, len(messages)-1; l < r; l, r = l+1, r-1 {
				messages[l], messages[r] = messages[r], messages[l]
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "inbox") {
					w.Write([]byte(`{"data":[]}`))
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"data": messages})
			}))
			defer s.Close()
			a := New(Config{OpenCodeURL: s.URL, SessionID: "ses", APIVersion: occlient.APIV2, ReplyTimeout: time.Second})
			got, err := a.awaitReply(context.Background(), "msg_ours")
			if (err != nil) != tc.wantErr {
				t.Fatalf("got %q err %v", got, err)
			}
			if tc.wantErr && got != "" {
				t.Fatalf("leaked %q", got)
			}
			if !tc.wantErr && got != "our answer" {
				t.Fatalf("got %q", got)
			}
			if strings.Contains(got, "PRIVATE") {
				t.Fatal("private content leaked")
			}
		})
	}
	t.Run("pending avoids history and cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "inbox") {
				w.Write([]byte(`{"data":[{"id":"msg_ours"}]}`))
				cancel()
				return
			}
			if r.URL.Query().Get("cursor") != "" {
				t.Error("walked history while pending")
			}
			w.Write([]byte(`{"data":[{"type":"idle","outcome":"succeeded"},{"type":"assistant","finish":"stop","content":[{"type":"text","text":"PRIVATE_OLD"}]}],"cursor":{"next":"old"}}`))
		}))
		defer s.Close()
		a := New(Config{OpenCodeURL: s.URL, SessionID: "ses", APIVersion: occlient.APIV2})
		got, err := a.awaitReply(ctx, "msg_ours")
		if err != context.Canceled || got != "" {
			t.Fatalf("%q %v", got, err)
		}
	})
	t.Run("three opaque pages", func(t *testing.T) {
		pages := 0
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "inbox") {
				w.Write([]byte(`{"data":[]}`))
				return
			}
			pages++
			q := r.URL.Query()
			switch q.Get("cursor") {
			case "":
				json.NewEncoder(w).Encode(map[string]any{"data": []json.RawMessage{json.RawMessage(idle)}, "cursor": map[string]string{"next": "opaque-one"}})
			case "opaque-one":
				if len(q) != 1 {
					t.Errorf("cursor combined with other parameters: %v", q)
				}
				json.NewEncoder(w).Encode(map[string]any{"data": []json.RawMessage{json.RawMessage(final)}, "cursor": map[string]string{"next": "opaque-two"}})
			case "opaque-two":
				if len(q) != 1 {
					t.Errorf("cursor combined with other parameters: %v", q)
				}
				json.NewEncoder(w).Encode(map[string]any{"data": []json.RawMessage{json.RawMessage(user)}})
			default:
				t.Fatal("unexpected cursor")
			}
		}))
		defer s.Close()
		a := New(Config{OpenCodeURL: s.URL, SessionID: "ses", APIVersion: occlient.APIV2})
		got, err := a.awaitReply(context.Background(), "msg_ours")
		if err != nil || got != "our answer" || pages != 3 {
			t.Fatalf("%q %v pages=%d", got, err, pages)
		}
	})
}
