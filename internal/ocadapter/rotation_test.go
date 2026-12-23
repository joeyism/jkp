package ocadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/joey/jkp/internal/jkpclient"
	"github.com/joey/jkp/internal/occlient"
)

func TestServiceRotationAdapterWaitingForReply(t *testing.T) {
	file := filepath.Join(t.TempDir(), "service.json")
	write := func(u, p string) {
		data, _ := json.Marshal(occlient.Service{URL: u, Password: p, PID: os.Getpid()})
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	input := ""
	posts := 0
	oldPolls := 0
	replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, p, _ := r.BasicAuth()
		if p != "new" {
			http.Error(w, "auth", 401)
			return
		}
		switch r.URL.Path {
		case "/api/info":
			w.Write([]byte(`{"version":"2.4.3","pid":1}`))
		case "/api/session/bound":
			w.Write([]byte(`{"data":{"id":"bound","location":{"directory":"/project"}}}`))
		case "/api/session/bound/inbox":
			w.Write([]byte(`{"data":[]}`))
		case "/api/session/bound/message":
			json.NewEncoder(w).Encode(map[string]any{"data": []any{
				map[string]string{"type": "idle", "outcome": "succeeded"},
				map[string]any{"type": "assistant", "finish": "stop", "content": []any{map[string]string{"type": "text", "text": "recovered answer"}}},
				map[string]string{"id": input, "type": "user"},
			}})
		default:
			t.Errorf("unexpected replacement request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer replacement.Close()
	original := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/bound/prompt":
			posts++
			var b map[string]string
			json.NewDecoder(r.Body).Decode(&b)
			input = b["id"]
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"id": input, "sessionID": "bound", "type": "user"}})
		case "/api/session/bound/inbox":
			oldPolls++
			if oldPolls == 1 {
				json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]string{"id": input}}})
				return
			}
			write(replacement.URL, "new")
			http.Error(w, "rotated", 401)
		default:
			t.Errorf("walked original transcript while queued: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer original.Close()
	write(original.URL, "old")
	a := New(Config{OpenCodeURL: original.URL, Password: "old", SessionID: "bound", Directory: "/project", ServiceFile: file, EndpointID: "ep", APIVersion: occlient.APIV2, PollInterval: time.Nanosecond, ReplyTimeout: time.Second})
	got, err := a.Handle(context.Background(), jkpclient.Event{ID: "ev", Body: "question"})
	if err != nil || got != "recovered answer" || posts != 1 || oldPolls != 2 {
		t.Fatalf("got=%q err=%v posts=%d old polls=%d", got, err, posts, oldPolls)
	}
}
