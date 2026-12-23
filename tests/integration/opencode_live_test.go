//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joey/jkp/internal/core"
	"github.com/joey/jkp/internal/irc"
	"github.com/joey/jkp/internal/localapi"
	"github.com/joey/jkp/internal/ocadapter"
	"github.com/joey/jkp/internal/occlient"
	"github.com/joey/jkp/internal/protocol"
)

// TestLiveOpenCodeEndToEnd drives the full path with real components:
//
//	reviewer IRC client -> Ergo -> jkp bridge/service -> OpenCode adapter
//	  -> a real OpenCode session (model reply) -> jkp -> Ergo -> reviewer
//
// It requires:
//   - the Ergo container from deploy/ergo (JKP_ERGO_ADDR, default 127.0.0.1:6667)
//   - a running OpenCode server (JKP_OC_URL, default http://127.0.0.1:4111)
//     authenticated with JKP_OC_PASSWORD
func TestLiveOpenCodeEndToEnd(t *testing.T) {
	ergo := ergoAddr(t)

	ocURL, ocPass, serviceFile, version := liveOpenCode(t)

	ensureAccounts(t, ergo, map[string]string{"jlive": "jlive-pw", "jrev": "jrev-pw"})

	// Bind a real OpenCode session to receive the participant input.
	sessionID := createOCSession(t, ocURL, ocPass, "jkp-live-e2e")
	t.Logf("bound OpenCode session %s", sessionID)

	// jkp core. The sender must actually transmit over IRC, so the endpoint's
	// own IRC client is the transport; a recording wrapper keeps evidence.
	var jkpMu sync.Mutex
	var routed []protocol.OutboundMessage

	agent := irc.NewRealClient(realConfig("jlive", "jlive-pw"))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(agent.Connect(context.Background()))
	defer func() { _ = agent.Disconnect() }()

	svc := core.NewService(senderFunc(func(m protocol.OutboundMessage) error {
		jkpMu.Lock()
		routed = append(routed, m)
		jkpMu.Unlock()
		return agent.Send(m) // real IRC transmission
	}), realClock{})

	must(svc.Register(core.Endpoint{
		ID: "jlive", Harness: "opencode", SessionID: sessionID, Nick: "jlive",
	}))
	must(svc.Enable("jlive"))

	br := irc.NewBridge(svc)
	stopAgent := br.Attach("jlive", agent)
	defer stopAgent()

	// The adapter bridges jkp's local API to the real OpenCode session. Serve
	// the local API on a loopback port the adapter polls.
	jkpMu.Lock()
	var svcRef = svc
	jkpMu.Unlock()
	apiSrv := httptest.NewServer(localapi.NewServer(svcRef, "live-token").Handler())
	defer apiSrv.Close()

	ad := ocadapter.New(ocadapter.Config{
		APIVersion:   version,
		ServiceFile:  serviceFile,
		OpenCodeURL:  ocURL,
		Username:     "opencode",
		Password:     ocPass,
		SessionID:    sessionID,
		JKPURL:       apiSrv.URL,
		JKPToken:     "live-token",
		EndpointID:   "jlive",
		PollInterval: 250 * time.Millisecond,
		ReplyTimeout: 90 * time.Second,
	})
	adCtx, adCancel := context.WithCancel(context.Background())
	defer adCancel()
	go func() { _ = ad.Run(adCtx) }()

	// The reviewer is a real IRC participant on real Ergo.
	reviewer := irc.NewRealClient(realConfig("jrev", "jrev-pw"))
	must(reviewer.Connect(context.Background()))
	defer func() { _ = reviewer.Disconnect() }()
	time.Sleep(500 * time.Millisecond)

	// Reviewer DMs the agent's nick. The agent must reach the real model and
	// route its reply back to this reviewer over IRC.
	must(reviewer.Send(protocol.OutboundMessage{
		ID: "out-live-1", EndpointID: "jrev", Kind: protocol.KindDM,
		Target: "jlive", Body: "Please reply with exactly: LIVE-E2E-OK", InReplyTo: "seed",
	}))

	t.Log("waiting for the model reply to travel back over IRC...")
	select {
	case ev := <-reviewer.Events():
		t.Logf("reviewer received: %q (from %s)", ev.Body, ev.Sender.Nick)
		if !strings.Contains(ev.Body, "LIVE-E2E-OK") {
			t.Fatalf("expected model to echo LIVE-E2E-OK, got %q", ev.Body)
		}
		if ev.Sender.Nick != "jlive" {
			t.Fatalf("reply must come from jlive, got %+v", ev.Sender)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("no reply reached the reviewer over IRC")
	}
}

func ocReachable(url, pass string) bool {
	_, err := occlient.Probe(url, "opencode", pass, &http.Client{Timeout: 3 * time.Second})
	return err == nil
}

func liveOpenCode(t *testing.T) (url, pass, serviceFile string, version occlient.APIVersion) {
	t.Helper()
	url, pass = os.Getenv("JKP_OC_URL"), os.Getenv("JKP_OC_PASSWORD")
	if url == "" && pass == "" {
		serviceFile = occlient.ServiceFile(os.Getenv)
		service, err := occlient.LoadService(serviceFile)
		if err != nil {
			t.Skipf("no explicit OpenCode server and local V2 registration unavailable: %v", err)
		}
		url, pass = service.URL, service.Password
	} else if url == "" {
		url = "http://127.0.0.1:4111"
	}
	var err error
	version, err = occlient.Probe(url, "opencode", pass, &http.Client{Timeout: 3 * time.Second})
	if err != nil {
		t.Skipf("OpenCode unavailable at %s: %v", url, err)
	}
	t.Logf("live OpenCode API %s at %s", version, url)
	return
}

func createOCSession(t *testing.T, url, pass, title string) string {
	t.Helper()
	version, err := occlient.Probe(url, "opencode", pass, &http.Client{Timeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	path := "/session"
	payload := map[string]any{"title": title}
	if version == occlient.APIV2 {
		path = "/api/session"
		payload["location"] = map[string]string{"directory": t.TempDir()}
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, url+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("opencode", pass)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("create session: HTTP %d", resp.StatusCode)
	}
	var out struct {
		ID   string `json:"id"`
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if version == occlient.APIV2 {
		out.ID = out.Data.ID
	}
	if out.ID == "" {
		t.Fatal("OpenCode did not return a session id")
	}
	t.Cleanup(func() {
		req, err := http.NewRequest(http.MethodDelete, url+path+"/"+out.ID, nil)
		if err != nil {
			t.Error(err)
			return
		}
		req.SetBasicAuth("opencode", pass)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Errorf("delete disposable OpenCode session: %v", err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			t.Errorf("delete disposable OpenCode session: HTTP %d", resp.StatusCode)
		}
	})
	return out.ID
}

// These are helper contract tests, not live-runtime acceptance evidence.
func TestOpenCodeLiveHelpersBothAPIs(t *testing.T) {
	for _, v2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("v2=%v", v2), func(t *testing.T) {
			var mu sync.Mutex
			deleted := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, pass, _ := r.BasicAuth()
				if pass != "secret" {
					http.Error(w, "unauthorized", 401)
					return
				}
				switch {
				case r.URL.Path == "/api/info" && v2:
					fmt.Fprintf(w, `{"version":"2.4.3","pid":%d,"urls":[]}`, os.Getpid())
				case r.URL.Path == "/global/health" && !v2:
					w.Write([]byte(`{"healthy":true,"version":"1.19.0"}`))
				case r.Method == "POST" && (r.URL.Path == "/session" && !v2 || r.URL.Path == "/api/session" && v2):
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body["title"] != "disposable" || v2 && body["location"] == nil {
						t.Errorf("create body: %v", body)
					}
					if v2 {
						w.Write([]byte(`{"data":{"id":"ses_disposable"}}`))
					} else {
						w.Write([]byte(`{"id":"ses_disposable"}`))
					}
				case r.Method == "GET" && r.URL.Path == "/api/session/ses_disposable/message" && v2:
					if r.URL.Query().Get("order") != "desc" {
						t.Error("V2 transcript must request descending order")
					}
					w.Write([]byte(`{"data":[{"type":"user","text":"PEER-TEXT"},{"type":"assistant","content":[{"type":"text","text":"ASSISTANT-TEXT"},{"type":"reasoning","text":"PRIVATE"},{"type":"tool","text":"PRIVATE-TOOL"}]},{"type":"synthetic","text":"NOTICE-TEXT"}]}`))
				case r.Method == "GET" && r.URL.Path == "/session/ses_disposable/message" && !v2:
					w.Write([]byte(`[{"info":{"role":"user"},"parts":[{"type":"text","text":"PEER-TEXT"},{"type":"reasoning","text":"PRIVATE"}]}]`))
				case r.Method == "DELETE" && (r.URL.Path == "/session/ses_disposable" && !v2 || r.URL.Path == "/api/session/ses_disposable" && v2):
					mu.Lock()
					deleted = true
					mu.Unlock()
					w.Write([]byte(`{}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			if !ocReachable(server.URL, "secret") {
				t.Fatal("helper did not identify server")
			}
			t.Run("disposable", func(t *testing.T) {
				session := createOCSession(t, server.URL, "secret", "disposable")
				texts := ocSessionTexts(t, server.URL, "secret", session)
				want := []string{"PEER-TEXT"}
				if v2 {
					want = append(want, "ASSISTANT-TEXT", "NOTICE-TEXT")
				}
				if strings.Join(texts, "\n") != strings.Join(want, "\n") {
					t.Fatalf("independent transcript read = %q", texts)
				}
				if got := waitForOCMessage(t, server.URL, "secret", session, time.Second, func(s string) bool { return s == "PEER-TEXT" }); got != "PEER-TEXT" {
					t.Fatalf("message = %q", got)
				}
			})
			mu.Lock()
			defer mu.Unlock()
			if !deleted {
				t.Fatal("disposable session not deleted by cleanup")
			}
		})
	}
}

var (
	_ = net.Dial
	_ = fmt.Sprintf
)
