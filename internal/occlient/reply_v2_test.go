package occlient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAwaitV2ReplySmallFirstPageFollowsCursor(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/bound/inbox":
			w.Write([]byte(`{"data":[]}`))
		case "/api/session/bound/message":
			calls++
			switch calls {
			case 1:
				if r.URL.Query().Get("limit") != "10" || r.URL.Query().Get("order") != "desc" {
					t.Errorf("initial query = %s, want limit=10 and order=desc", r.URL.RawQuery)
				}
				w.Write([]byte(`{"data":[{"type":"idle","outcome":"succeeded"},{"type":"assistant","finish":"stop","content":[{"type":"text","text":"final answer"}]}],"cursor":{"next":"page-2 +/="}}`))
			case 2:
				if r.URL.Query().Get("cursor") != "page-2 +/=" || len(r.URL.Query()) != 1 {
					t.Errorf("cursor query = %s, want only opaque cursor", r.URL.RawQuery)
				}
				w.Write([]byte(`{"data":[{"id":"msg_input","type":"user"}]}`))
			default:
				t.Error("unexpected message poll")
				http.Error(w, "unexpected poll", http.StatusBadRequest)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	c := Client{BaseURL: s.URL, Version: APIV2}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	text, err := c.AwaitV2Reply(ctx, "bound", "msg_input", time.Millisecond)
	if err != nil || text != "final answer" || calls != 2 {
		t.Fatalf("text=%q err=%v calls=%d", text, err, calls)
	}
}

func TestAwaitV2ReplyLargeMessageResponse(t *testing.T) {
	body := `{"data":[{"type":"idle","outcome":"succeeded"},{"type":"assistant","finish":"stop","content":[{"type":"text","text":"final answer"}]},{"id":"msg_input","type":"user","content":[{"type":"text","text":"` + strings.Repeat("x", 5*1024*1024) + `"}]}]}`
	if !json.Valid([]byte(body)) || len(body) <= 4*1024*1024 {
		t.Fatal("fixture must be valid JSON larger than 4 MiB")
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/session/bound/inbox":
			w.Write([]byte(`{"data":[]}`))
		case "/api/session/bound/message":
			w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	c := Client{BaseURL: s.URL, Version: APIV2}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	text, err := c.AwaitV2Reply(ctx, "bound", "msg_input", time.Millisecond)
	if err != nil || text != "final answer" {
		t.Fatalf("text=%q err=%v", text, err)
	}
}

func TestAwaitV2ReplyRepeatedCursor(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/inbox") {
			w.Write([]byte(`{"data":[]}`))
			return
		}
		calls++
		w.Write([]byte(`{"data":[],"cursor":{"next":"same-opaque-cursor"}}`))
	}))
	defer s.Close()
	c := Client{BaseURL: s.URL, Version: APIV2}
	text, err := c.AwaitV2Reply(context.Background(), "bound", "msg_input", time.Millisecond)
	if err == nil || text != "" || calls != 2 {
		t.Fatalf("text=%q err=%v calls=%d", text, err, calls)
	}
}

func TestAwaitV2ReplyScriptedStreaming(t *testing.T) {
	polls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/inbox") {
			w.Write([]byte(`{"data":[]}`))
			return
		}
		polls++
		switch polls {
		case 1:
			w.Write([]byte(`{"data":[{"type":"assistant","finish":"tool-calls","content":[{"type":"text","text":"PRIVATE_TOOL"}]},{"id":"msg_input","type":"user"}]}`))
		case 2:
			w.Write([]byte(`{"data":[{"type":"assistant","finish":"","content":[{"type":"text","text":"PRIVATE_STREAM"}]},{"id":"msg_input","type":"user"}]}`))
		case 3:
			w.Write([]byte(`{"data":[{"type":"idle","outcome":"succeeded"},{"type":"assistant","finish":"stop","error":null,"content":[{"type":"reasoning","text":"PRIVATE_REASONING"},{"type":"text","text":"final answer"}]},{"id":"msg_input","type":"user"}]}`))
		default:
			t.Error("unexpected poll")
		}
	}))
	defer s.Close()
	c := Client{BaseURL: s.URL, Version: APIV2}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	text, err := c.AwaitV2Reply(ctx, "bound", "msg_input", time.Nanosecond)
	if err != nil || text != "final answer" || polls != 3 {
		t.Fatalf("text=%q err=%v polls=%d", text, err, polls)
	}
}
