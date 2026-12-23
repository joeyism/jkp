package occlient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestQueueNoticeDistinctCallsAndIdempotentRetry(t *testing.T) {
	var ids []string
	items := map[string]bool{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		id, _ := body["id"].(string)
		if r.URL.Path != "/api/session/bound/synthetic" || !regexp.MustCompile(`^msg_[0-9a-f]{32}$`).MatchString(id) {
			t.Errorf("invalid request: %s %#v", r.URL.Path, body)
		}
		ids = append(ids, id)
		items[id] = true
		if len(ids) == 1 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.Write([]byte(`{"data":{}}`))
	}))
	defer s.Close()
	c := Client{BaseURL: s.URL, Version: APIV2}
	for i := 0; i < 2; i++ {
		if err := c.QueueNotice(context.Background(), "bound", "endpoint", "identical error"); err != nil {
			t.Fatal(err)
		}
	}
	if len(ids) != 3 || ids[0] != ids[1] || ids[1] == ids[2] || len(items) != 2 {
		t.Fatalf("requests=%v inbox items=%d; want stable retry and distinct calls", ids, len(items))
	}
}

func TestV2QueuesPromptInBoundSession(t *testing.T) {
	calls := 0
	items := map[string]bool{}
	var first string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/session/ses_bound/prompt" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		id, _ := body["id"].(string)
		if id == "" || body["delivery"] != "queue" || len(body) != 3 {
			t.Errorf("invalid body: %#v", body)
		}
		if calls == 0 {
			first = id
		}
		if id != first {
			t.Errorf("changed id")
		}
		items[id] = true
		calls++
		if calls == 1 {
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"id": id, "sessionID": "ses_bound", "type": "user"}})
	}))
	defer s.Close()
	c := Client{BaseURL: s.URL, Version: APIV2}
	id, err := c.QueuePrompt(context.Background(), "ses_bound", "endpoint", "event", "[JKP-MSG:event] owner:\nhello")
	if err != nil {
		t.Fatal(err)
	}
	if id != first || calls != 2 || len(items) != 1 {
		t.Fatalf("id=%s calls=%d items=%d", id, calls, len(items))
	}
}

func TestV2RejectsUnexpectedQueuedIdentity(t *testing.T) {
	for _, body := range []string{
		`{"data":{"id":"wrong","sessionID":"bound","type":"user"}}`,
		`{"data":{"id":"ID","sessionID":"other","type":"user"}}`,
		`{"data":{"id":"ID","sessionID":"bound","type":"synthetic"}}`,
	} {
		t.Run(body, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var p map[string]string
				json.NewDecoder(r.Body).Decode(&p)
				w.Write([]byte(strings.ReplaceAll(body, `"ID"`, `"`+p["id"]+`"`)))
			}))
			defer s.Close()
			c := Client{BaseURL: s.URL, Version: APIV2}
			id, err := c.QueuePrompt(context.Background(), "bound", "ep", "ev", "text")
			if err == nil || id != "" {
				t.Fatalf("id=%q err=%v", id, err)
			}
		})
	}
}
