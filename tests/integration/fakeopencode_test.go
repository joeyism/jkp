//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestScriptedOpenCodeV2Contract(t *testing.T) {
	f := newScriptedOpenCodeV2(t, "secret")
	a := f.addSession("ses_a", "/project/a", func(_ int, input string) (string, bool) { return "A:" + input, true })
	b := f.addSession("ses_b", "/project/b", func(_ int, input string) (string, bool) { return "B:" + input, true })
	f.addSession("ses_c", "/project/c", func(int, string) (string, bool) { return "", false })
	request := func(method, path, body string, status int) map[string]any {
		t.Helper()
		req, err := http.NewRequest(method, f.server.URL+path, bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("opencode", "secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("%s %s: HTTP %d", method, path, resp.StatusCode)
		}
		if status != 200 {
			return nil
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	info := request("GET", "/api/info", "", 200)
	if info["version"] != "2.4.3" || info["pid"] != float64(os.Getpid()) {
		t.Fatalf("info=%v", info)
	}
	list := request("GET", "/api/session?parentID=null&archived=false&order=desc", "", 200)
	next := list["cursor"].(map[string]any)["next"].(string)
	list2 := request("GET", "/api/session?cursor="+next, "", 200)
	if len(list["data"].([]any)) != 2 || len(list2["data"].([]any)) != 1 {
		t.Fatal("session pagination")
	}
	filtered := request("GET", "/api/session?directory=%2Fproject%2Fa&parentID=null&archived=false&order=desc", "", 200)
	if len(filtered["data"].([]any)) != 1 {
		t.Fatal("directory filter")
	}
	request("GET", "/api/session/ses_a", "", 200)
	for _, id := range []string{"ses_a", "ses_b"} {
		body := `{"id":"msg_0123456789abcdef0123456789abcdef","text":"hello","delivery":"queue"}`
		request("POST", "/api/session/"+id+"/prompt", body, 200)
		request("POST", "/api/session/"+id+"/prompt", body, 200)
	}
	if a.UserCount() != 1 || b.UserCount() != 1 {
		t.Fatal("deduplication must be per session")
	}
	request("POST", "/api/session/ses_a/prompt", `{"id":"bad","delivery":"queue"}`, 400)
	request("POST", "/api/session/ses_a/synthetic", `{"id":"msg_1111","delivery":"queue"}`, 400)
	request("POST", "/api/session/ses_a/synthetic", `{"id":"msg_1111","text":"notice","delivery":"queue","resume":true}`, 200)
	request("GET", "/api/session/ses_a/inbox", "", 200)
	transcript := request("GET", "/api/session/ses_a/message?order=desc", "", 200)
	inputs := map[string]string{}
	for _, raw := range transcript["data"].([]any) {
		message := raw.(map[string]any)
		typ := message["type"].(string)
		if typ == "user" || typ == "synthetic" {
			if _, exists := message["content"]; exists {
				t.Fatalf("%s must use top-level text, not content: %v", typ, message)
			}
			inputs[typ], _ = message["text"].(string)
		}
	}
	if inputs["user"] != "hello" || inputs["synthetic"] != "notice" {
		t.Fatalf("input texts = %v", inputs)
	}
	request("GET", "/api/session/ses_a/message?order=desc&cursor=older:1", "", 400)
	page := request("GET", "/api/session/ses_b/message?order=desc&limit=1", "", 200)
	if page["data"].([]any)[0].(map[string]any)["type"] != "idle" {
		t.Fatal("newest first")
	}
	cursor := page["cursor"].(map[string]any)["next"].(string)
	page = request("GET", "/api/session/ses_b/message?cursor="+cursor, "", 200)
	messages := page["data"].([]any)
	if len(messages) != 2 || messages[0].(map[string]any)["finish"] != "stop" {
		t.Fatalf("messages=%v", messages)
	}
}

type scriptedOpenCode struct {
	server    *httptest.Server
	sessionID string
	password  string
	respond   func(turn int, input string) (string, bool)

	mu          sync.Mutex
	turns       int
	userCount   int
	users       []string
	userHistory []string
	message     []map[string]any
	nextID      int
}

// scriptedOpenCodeV2 implements the V2 wire contract independently of the V1
// handler above. One daemon owns many sessions, as the real shared service does.
type scriptedOpenCodeV2 struct {
	server   *httptest.Server
	password string
	mu       sync.Mutex
	sessions map[string]*scriptedV2Session
}

type scriptedV2Session struct {
	id, directory  string
	respond        func(int, string) (string, bool)
	turns          int
	users, history []string
	messages       []map[string]any
	accepted       map[string]string
	server         *scriptedOpenCodeV2
}

func newScriptedOpenCodeV2(t *testing.T, password string) *scriptedOpenCodeV2 {
	f := &scriptedOpenCodeV2{password: password, sessions: map[string]*scriptedV2Session{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(f.server.Close)
	return f
}

func (f *scriptedOpenCodeV2) addSession(id, directory string, respond func(int, string) (string, bool)) *scriptedV2Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &scriptedV2Session{id: id, directory: directory, respond: respond, accepted: map[string]string{}, server: f}
	f.sessions[id] = s
	return s
}

func (s *scriptedV2Session) URL() string { return s.server.server.URL }
func (s *scriptedV2Session) UserCount() int {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	return len(s.history)
}
func (s *scriptedV2Session) AllUsers() []string {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	return append([]string(nil), s.history...)
}
func (s *scriptedV2Session) WaitUser(ctx context.Context) string {
	for {
		s.server.mu.Lock()
		if len(s.users) > 0 {
			text := s.users[0]
			s.users = s.users[1:]
			s.server.mu.Unlock()
			return text
		}
		s.server.mu.Unlock()
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(10 * time.Millisecond):
		}
	}
}
func (s *scriptedV2Session) record() map[string]any {
	return map[string]any{"id": s.id, "parentID": nil, "location": map[string]any{"directory": s.directory}, "time": map[string]any{"created": 1, "updated": 2}}
}
func (f *scriptedOpenCodeV2) serveHTTP(w http.ResponseWriter, r *http.Request) {
	u, p, ok := r.BasicAuth()
	if !ok || u != "opencode" || p != f.password {
		http.Error(w, "unauthorized", 401)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	f.mu.Lock()
	defer f.mu.Unlock()
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.Method == "GET" && r.URL.Path == "/api/info" {
		write(map[string]any{"version": "2.4.3", "pid": os.Getpid(), "urls": []string{f.server.URL}, "paths": map[string]string{"tmp": "/tmp"}})
		return
	}
	if r.Method == "GET" && r.URL.Path == "/api/session" {
		data := []map[string]any{}
		ids := make([]string, 0, len(f.sessions))
		for id := range f.sessions {
			ids = append(ids, id)
		}
		sort.Sort(sort.Reverse(sort.StringSlice(ids)))
		for _, id := range ids {
			s := f.sessions[id]
			if dir := r.URL.Query().Get("directory"); dir == "" || dir == s.directory {
				data = append(data, s.record())
			}
		}
		start := 0
		if cursor := r.URL.Query().Get("cursor"); cursor != "" {
			var err error
			start, err = strconv.Atoi(strings.TrimPrefix(cursor, "sessions:"))
			if err != nil || start < 0 || start > len(data) {
				http.Error(w, "bad cursor", 400)
				return
			}
		}
		end := min(start+2, len(data))
		var next any
		if end < len(data) {
			next = fmt.Sprintf("sessions:%d", end)
		}
		write(map[string]any{"data": data[start:end], "cursor": map[string]any{"next": next}})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "api" || parts[1] != "session" {
		http.NotFound(w, r)
		return
	}
	s := f.sessions[parts[2]]
	if s == nil {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 3 && r.Method == "GET" {
		write(map[string]any{"data": s.record()})
		return
	}
	if len(parts) != 4 {
		http.NotFound(w, r)
		return
	}
	kind := parts[3]
	if r.Method == "POST" && (kind == "prompt" || kind == "synthetic") {
		var body struct {
			ID, Text, Delivery string
			Resume             bool
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || !regexp.MustCompile(`^msg_[0-9a-f]+$`).MatchString(body.ID) || body.Delivery != "queue" || (kind == "synthetic" && !body.Resume) {
			http.Error(w, "invalid queued input", 400)
			return
		}
		typ := "user"
		if kind == "synthetic" {
			typ = "synthetic"
		}
		if _, exists := s.accepted[body.ID]; !exists {
			s.accepted[body.ID] = typ
			s.users = append(s.users, body.Text)
			s.history = append(s.history, body.Text)
			s.messages = append(s.messages, map[string]any{"id": body.ID, "sessionID": s.id, "type": typ, "text": body.Text})
			s.turns++
			if answer, send := s.respond(s.turns, body.Text); send {
				s.messages = append(s.messages, map[string]any{"id": fmt.Sprintf("msg_answer_%d", s.turns), "type": "assistant", "finish": "stop", "content": []map[string]string{{"type": "text", "text": answer}}})
				s.messages = append(s.messages, map[string]any{"id": fmt.Sprintf("msg_idle_%d", s.turns), "type": "idle", "outcome": "succeeded"})
			}
		}
		write(map[string]any{"data": map[string]string{"id": body.ID, "sessionID": s.id, "type": s.accepted[body.ID]}})
		return
	}
	if r.Method == "GET" && kind == "inbox" {
		write(map[string]any{"data": []any{}})
		return
	}
	if r.Method == "GET" && kind == "message" {
		q := r.URL.Query()
		if q.Get("cursor") != "" && q.Get("order") != "" {
			http.Error(w, "order and cursor are exclusive", 400)
			return
		}
		start := len(s.messages)
		if cursor := q.Get("cursor"); cursor != "" {
			n, err := strconv.Atoi(strings.TrimPrefix(cursor, "older:"))
			if err != nil || n < 0 || n > start {
				http.Error(w, "bad cursor", 400)
				return
			}
			start = n
		}
		limit := 50
		if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
			limit = n
		}
		end := max(0, start-limit)
		data := []map[string]any{}
		for i := start - 1; i >= end; i-- {
			data = append(data, s.messages[i])
		}
		var next any
		if end > 0 {
			next = fmt.Sprintf("older:%d", end)
		}
		write(map[string]any{"data": data, "cursor": map[string]any{"next": next}})
		return
	}
	http.NotFound(w, r)
}

func newScriptedOpenCode(t *testing.T, sessionID, password string, respond func(int, string) (string, bool)) *scriptedOpenCode {
	t.Helper()
	f := &scriptedOpenCode{
		sessionID: sessionID,
		password:  password,
		respond:   respond,
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(f.server.Close)
	return f
}

func (f *scriptedOpenCode) URL() string { return f.server.URL }

func (f *scriptedOpenCode) serveHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, ok := r.BasicAuth()
	if !ok || user != "opencode" || pass != f.password {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/global/health":
		_ = json.NewEncoder(w).Encode(map[string]any{"healthy": true, "version": "1.19.0"})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompt_async"):
		var req struct {
			Parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"parts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Parts) == 0 {
			http.Error(w, "bad prompt", http.StatusBadRequest)
			return
		}
		text := req.Parts[0].Text
		f.mu.Lock()
		f.turns++
		turn := f.turns
		f.userCount++
		f.nextID++
		userID := fmt.Sprintf("user-%d", f.nextID)
		f.users = append(f.users, text)
		f.userHistory = append(f.userHistory, text)
		f.message = append(f.message, map[string]any{
			"info":  map[string]any{"id": userID, "role": "user", "parentID": ""},
			"parts": []map[string]any{{"type": "text", "text": text}},
		})
		f.mu.Unlock()

		answer, send := f.respond(turn, text)
		if send {
			f.mu.Lock()
			f.nextID++
			assistantID := fmt.Sprintf("assistant-%d", f.nextID)
			f.message = append(f.message, map[string]any{
				"info":  map[string]any{"id": assistantID, "role": "assistant", "parentID": userID, "finish": "stop"},
				"parts": []map[string]any{{"type": "text", "text": answer}},
			})
			f.mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/message"):
		f.mu.Lock()
		messages := append([]map[string]any(nil), f.message...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(messages)
	default:
		http.NotFound(w, r)
	}
}

func (f *scriptedOpenCode) WaitUser(ctx context.Context) string {
	ticker := make(chan struct{})
	go func() {
		for {
			f.mu.Lock()
			if len(f.users) > 0 {
				f.mu.Unlock()
				close(ticker)
				return
			}
			f.mu.Unlock()
			select {
			case <-ctx.Done():
				close(ticker)
				return
			default:
			}
			select {
			case <-ctx.Done():
				close(ticker)
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	select {
	case <-ticker:
	case <-ctx.Done():
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.users) == 0 {
		return ""
	}
	text := f.users[0]
	f.users = f.users[1:]
	return text
}

func (f *scriptedOpenCode) UserCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.userCount
}

func (f *scriptedOpenCode) AllUsers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.userHistory...)
}
