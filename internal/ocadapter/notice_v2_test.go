package ocadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/joey/jkp/internal/jkpclient"
	"github.com/joey/jkp/internal/occlient"
)

func TestV2NoticeIsOneWay(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/api/session/ses_bound/synthetic" {
			t.Errorf("notice waited for response: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		var p map[string]any
		json.NewDecoder(r.Body).Decode(&p)
		if len(p) != 5 || p["text"] != "[JKP-NOTICE] delivery failed" || p["description"] != "jkp delivery notice" || p["delivery"] != "queue" || p["resume"] != true {
			t.Errorf("wrong notice: %#v", p)
		}
		id, _ := p["id"].(string)
		if !regexp.MustCompile(`^msg_[a-f0-9]+$`).MatchString(id) {
			t.Errorf("invalid id %q", id)
		}
		w.Write([]byte(`{"data":{"id":"notice"}}`))
	}))
	defer s.Close()
	a := New(Config{OpenCodeURL: s.URL, SessionID: "ses_bound", EndpointID: "endpoint", APIVersion: occlient.APIV2})
	if err := a.NotifyError(context.Background(), "[JKP-NOTICE] delivery failed"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d", calls)
	}
}

func TestV2NoticeBesidePeerRequest(t *testing.T) {
	id := ""
	noticeID := ""
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		switch r.URL.Path {
		case "/api/session/bound/synthetic":
			json.NewDecoder(r.Body).Decode(&b)
			noticeID = b["id"].(string)
			w.Write([]byte(`{}`))
		case "/api/session/bound/prompt":
			json.NewDecoder(r.Body).Decode(&b)
			id = b["id"].(string)
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"id": id, "sessionID": "bound", "type": "user"}})
		case "/api/session/bound/inbox":
			w.Write([]byte(`{"data":[]}`))
		case "/api/session/bound/message":
			json.NewEncoder(w).Encode(map[string]any{"data": []any{
				map[string]string{"type": "idle", "outcome": "succeeded"},
				map[string]any{"type": "assistant", "finish": "stop", "content": []any{map[string]string{"type": "text", "text": "peer answer"}}},
				map[string]string{"id": id, "type": "user"},
				map[string]string{"type": "idle", "outcome": "succeeded"},
				map[string]any{"type": "assistant", "finish": "stop", "content": []any{map[string]string{"type": "text", "text": "PRIVATE_NOTICE_RESPONSE"}}},
				map[string]string{"id": noticeID, "type": "synthetic"},
			}})
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	a := New(Config{OpenCodeURL: s.URL, SessionID: "bound", EndpointID: "ep", APIVersion: occlient.APIV2})
	if err := a.NotifyError(context.Background(), "notice"); err != nil {
		t.Fatal(err)
	}
	got, err := a.Handle(context.Background(), jkpclient.Event{ID: "event", Body: "question"})
	if err != nil || got != "peer answer" {
		t.Fatalf("got %q err=%v", got, err)
	}
}
