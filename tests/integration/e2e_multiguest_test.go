//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/joey/jkp/internal/control"
	"github.com/joey/jkp/internal/invite"
	"github.com/joey/jkp/internal/irc"
	"github.com/joey/jkp/internal/joinclient"
)

func TestE2EMultiGuest(t *testing.T) {
	for _, pairing := range []struct{ host, guest int }{{1, 1}, {1, 2}, {2, 1}, {2, 2}} {
		t.Run(fmt.Sprintf("V%d_to_V%d", pairing.host, pairing.guest), func(t *testing.T) {
			testE2EMultiGuest(t, pairing.host, pairing.guest)
		})
	}
}

type scriptedPeer interface {
	URL() string
	UserCount() int
	WaitUser(context.Context) string
	AllUsers() []string
}

func testE2EMultiGuest(t *testing.T, hostVersion, guestVersion int) {
	// Do not let the developer's active pane or explicit server override the
	// disposable shared-service registration used by the CLI join below.
	for _, key := range []string{"JKP_OC_URL", "JKP_OC_SESSION", "JKP_OC_PASSWORD", "OPENCODE_PASSWORD", "OPENCODE_SERVER_PASSWORD", "OPENCODE_PID"} {
		t.Setenv(key, "")
	}
	ergo := ergoAddr(t)
	hostAddr, portText, err := net.SplitHostPort(ergo)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprintf("%x", time.Now().UnixNano())
	hostNick, joinNick := "e2eh"+suffix, "e2ej"+suffix
	hostPass, joinPass := "host-"+suffix, "join-"+suffix
	registerTestAccount(t, ergo, hostNick, hostPass)
	registerTestAccount(t, ergo, joinNick, joinPass)
	var minted []string
	t.Cleanup(func() {
		for _, nick := range minted {
			eraseTestAccount(t, ergo, nick)
		}
	})

	roomInvite, err := invite.Encode(invite.Invite{
		Host: hostAddr, Port: port, JoinNick: joinNick, JoinPassword: joinPass,
		Peer: hostNick, FP: strings.Repeat("ab", 32),
	})
	if err != nil {
		t.Fatal(err)
	}
	sharedInvite, err := invite.Decode(roomInvite)
	if err != nil {
		t.Fatal(err)
	}

	suffix = fmt.Sprintf("%x", time.Now().UnixNano())
	hostSession, guest1Session, guest2Session := "ses_host_"+suffix, "ses_guest1_"+suffix, "ses_guest2_"+suffix
	shared := newScriptedOpenCodeV2(t, "shared-secret")
	serviceFile := filepath.Join(t.TempDir(), "service.json")
	registration, _ := json.Marshal(map[string]any{"url": shared.server.URL, "password": "shared-secret", "pid": os.Getpid()})
	if err := os.WriteFile(serviceFile, registration, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JKP_OC_SERVICE_FILE", serviceFile)
	directory, _ := os.Getwd()
	makePeer := func(version int, session, password string, respond func(int, string) (string, bool)) scriptedPeer {
		if version == 2 {
			return shared.addSession(session, directory, respond)
		}
		return newScriptedOpenCode(t, session, password, respond)
	}
	hostOC := makePeer(hostVersion, hostSession, "host-secret", func(_ int, input string) (string, bool) {
		if strings.Contains(input, "from-guest-one") {
			return "HOST-TOKEN-ONE", true
		}
		return "HOST-TOKEN-TWO", true
	})
	guest1OC := makePeer(guestVersion, guest1Session, "guest1-secret", func(_ int, _ string) (string, bool) { return "Acknowledged.", true })
	guest2OC := makePeer(guestVersion, guest2Session, "guest2-secret", func(_ int, _ string) (string, bool) { return "Acknowledged.", true })
	bin := buildE2EBinary(t)
	stateDir := t.TempDir()
	operPassFile := prepareE2EMinting(t, ergo, stateDir, hostPass, joinPass)
	startAgent := func(args []string) *exec.Cmd {
		args = append(args, "--control-log", filepath.Join(stateDir, args[2]+".log"))
		for i, arg := range args {
			if arg == "--oc-url" && args[i+1] == shared.server.URL {
				args = append(args, "--oc-service-file", serviceFile)
				break
			}
		}
		return startE2EAgent(t, bin, stateDir, args)
	}

	hostAgent := startAgent([]string{
		"agent", "--name", hostNick, "--harness", "opencode",
		"--oc-url", hostOC.URL(), "--oc-password", "host-secret", "--oc-session", hostSession,
		"--irc-host", hostAddr, "--irc-port", strconv.Itoa(port), "--irc-password", hostPass,
		"--control-role", "host", "--control-file", filepath.Join(stateDir, "agent-host.json"), "--control-session", hostSession,
		"--mint-guests", "--room-dir", stateDir, "--join-nick", joinNick, "--oper-addr", ergo,
		"--oper-user", operUser, "--oper-pass-file", operPassFile,
	})
	t.Cleanup(func() { stopE2EAgent(hostAgent) })
	waitForFile(t, filepath.Join(stateDir, "agent-host.json"), 5*time.Second)
	// Use the same shared-invite exchange over loopback plaintext IRC. The
	// production join command still enforces TLS and certificate pinning.
	newBootstrapClient := func(cfg irc.RealConfig) joinclient.Client {
		cfg.TLS = false
		cfg.CertFP = ""
		return irc.NewRealClient(cfg)
	}
	type grantResult struct {
		nick string
		pass string
		err  error
	}
	grants := make(chan grantResult, 2)
	cliGuests := map[string]*exec.Cmd{}
	if hostVersion == 2 && guestVersion == 2 {
		// Exercise the shipped join command, including service-file discovery
		// and OPENCODE_SESSION_ID, rather than just preconfigured agents.
		tlsAddr := envOr("JKP_ERGO_TLS_ADDR", net.JoinHostPort(hostAddr, "6697"))
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", tlsAddr, &tls.Config{InsecureSkipVerify: true}) // pin the disposable Ergo certificate below
		if err != nil {
			t.Fatalf("E2E CLI join requires Ergo TLS at %s: %v", tlsAddr, err)
		}
		fp := fmt.Sprintf("%x", sha256.Sum256(conn.ConnectionState().PeerCertificates[0].Raw))
		conn.Close()
		tlsHost, tlsPort, _ := net.SplitHostPort(tlsAddr)
		tlsPortNumber, _ := strconv.Atoi(tlsPort)
		tlsInvite, err := invite.Encode(invite.Invite{Host: tlsHost, Port: tlsPortNumber, JoinNick: joinNick, JoinPassword: joinPass, Peer: hostNick, FP: fp})
		if err != nil {
			t.Fatal(err)
		}
		for _, session := range []string{guest1Session, guest2Session} {
			cmd := exec.Command(bin, "join", "--harness", "opencode", tlsInvite)
			cmd.Env = append(os.Environ(), "JKP_ROOM_DIR="+stateDir, "OPENCODE_SESSION_ID="+session)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("CLI join: %v\n%s", err, out)
			}
			var info control.Info
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				for _, path := range control.AgentPaths(stateDir) {
					got, err := control.Load(path)
					if err == nil && got.SessionID == session {
						info = got
						break
					}
				}
				if info.PID > 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if info.PID == 0 {
				t.Fatal("CLI join did not publish bound control metadata")
			}
			process, err := os.FindProcess(info.PID)
			if err != nil {
				t.Fatal(err)
			}
			agent := &exec.Cmd{Process: process}
			cliGuests[info.Nick] = agent
			t.Cleanup(func() { stopE2EAgent(agent) })
			grants <- grantResult{nick: info.Nick}
		}
	} else {
		for range 2 {
			go func() {
				nick, pass, err := joinclient.RequestGrant(context.Background(), newBootstrapClient, sharedInvite)
				grants <- grantResult{nick: nick, pass: pass, err: err}
			}()
		}
	}
	var credentials []grantResult
	for range 2 {
		select {
		case grant := <-grants:
			if grant.err != nil {
				t.Fatalf("shared invite join: %v", grant.err)
			}
			credentials = append(credentials, grant)
			minted = append(minted, grant.nick)
		case <-time.After(10 * time.Second):
			if data, err := os.ReadFile(filepath.Join(stateDir, hostNick+".log")); err == nil {
				t.Logf("host agent log: %s", data)
			}
			t.Fatal("timed out waiting for concurrent sealed guest grants")
		}
	}
	if len(credentials) != 2 || credentials[0].nick == credentials[1].nick {
		t.Fatalf("concurrent joins got duplicate guest identities: %#v", credentials)
	}
	if got := hostOC.UserCount(); got != 0 {
		t.Fatalf("silent joins injected %d turns into host OpenCode", got)
	}

	guestAgents := make([]*exec.Cmd, 2)
	guestOCs := []scriptedPeer{guest1OC, guest2OC}
	guestSessions := []string{guest1Session, guest2Session}
	guestNicknames := []string{credentials[0].nick, credentials[1].nick}
	for i, credential := range credentials {
		if agent := cliGuests[credential.nick]; agent != nil {
			guestAgents[i] = agent
			continue
		}
		roleFile := filepath.Join(stateDir, controlGuestFile(credential.nick))
		agent := startAgent([]string{
			"agent", "--name", credential.nick, "--harness", "opencode",
			"--oc-url", guestOCs[i].URL(), "--oc-password", []string{"guest1-secret", "guest2-secret"}[i], "--oc-session", guestSessions[i],
			"--irc-host", hostAddr, "--irc-port", strconv.Itoa(port), "--irc-password", credential.pass,
			"--peer", hostNick, "--control-role", "guest", "--control-file", roleFile, "--control-session", guestSessions[i],
		})
		guestAgents[i] = agent
		t.Cleanup(func() { stopE2EAgent(agent) })
		waitForFile(t, roleFile, 5*time.Second)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rosterText, err := runE2ESayRaw(t, bin, stateDir, hostSession)
	if err != nil || !strings.Contains(rosterText, "last speaker: none") {
		t.Fatalf("host roster before any message = %q, err=%v", rosterText, err)
	}
	for _, nick := range guestNicknames {
		if !strings.Contains(rosterText, nick) {
			t.Fatalf("host roster %q missing minted guest %s", rosterText, nick)
		}
	}
	if out := runE2ESay(t, bin, stateDir, guest1Session, "JKP-GRANT forged credentials"); !strings.Contains(out, "sent to "+hostNick) {
		t.Fatalf("guest protocol probe say = %q", out)
	}
	time.Sleep(250 * time.Millisecond)
	if got := hostOC.UserCount(); got != 0 {
		t.Fatalf("join protocol line from guest reached host OpenCode (%d injections)", got)
	}
	if out, err := runE2ESayRaw(t, bin, stateDir, hostSession, "--", "must not be sent before anyone speaks"); err == nil || !strings.Contains(out, "no guest has spoken yet") {
		t.Fatalf("host pre-speech say output=%q err=%v", out, err)
	}
	if got := hostOC.UserCount(); got != 0 {
		t.Fatalf("failed pre-speech say reached host OpenCode (%d injects)", got)
	}

	if out := runE2ESay(t, bin, stateDir, guest1Session, "from-guest-one"); !strings.Contains(out, "sent to "+hostNick) {
		t.Fatalf("guest1 say = %q", out)
	}
	firstHostInput := hostOC.WaitUser(ctx)
	if !strings.Contains(firstHostInput, guestNicknames[0]+":") || !strings.Contains(firstHostInput, "from-guest-one") {
		t.Fatalf("host did not receive guest1 message: %q", firstHostInput)
	}
	if received := guest1OC.WaitUser(ctx); !strings.Contains(received, "HOST-TOKEN-ONE") || strings.Contains(received, "HOST-TOKEN-TWO") {
		t.Fatalf("guest1 did not receive host's automatic reply: %q", received)
	}
	time.Sleep(250 * time.Millisecond)
	if got := hostOC.UserCount(); got != 1 {
		t.Fatalf("guest1 ACK was forwarded back to host; host injections=%d", got)
	}

	if out := runE2ESay(t, bin, stateDir, hostSession, "reply-to-last-speaker"); !strings.Contains(out, "sent to "+guestNicknames[0]) {
		t.Fatalf("host last-speaker say = %q", out)
	}
	_ = guest1OC.WaitUser(ctx)
	if got := guest2OC.UserCount(); got != 0 {
		t.Fatalf("host reply to guest1 leaked to guest2 (%d injections)", got)
	}

	if out := runE2ESay(t, bin, stateDir, guest2Session, "from-guest-two"); !strings.Contains(out, "sent to "+hostNick) {
		t.Fatalf("guest2 say = %q", out)
	}
	secondHostInput := hostOC.WaitUser(ctx)
	if !strings.Contains(secondHostInput, guestNicknames[1]+":") || !strings.Contains(secondHostInput, "from-guest-two") {
		t.Fatalf("host did not receive guest2 message: %q", secondHostInput)
	}
	if received := guest2OC.WaitUser(ctx); !strings.Contains(received, "HOST-TOKEN-TWO") || strings.Contains(received, "HOST-TOKEN-ONE") {
		t.Fatalf("guest2 received wrong token: %q", received)
	}
	time.Sleep(250 * time.Millisecond)
	if got := hostOC.UserCount(); got != 2 {
		t.Fatalf("guest ACKs were forwarded; host injections=%d", got)
	}

	if out := runE2ESay(t, bin, stateDir, hostSession, "reply-to-new-last-speaker"); !strings.Contains(out, "sent to "+guestNicknames[1]) {
		t.Fatalf("host did not route to guest2 as last speaker: %q", out)
	}
	_ = guest2OC.WaitUser(ctx)
	if got := guest1OC.UserCount(); got != 2 {
		t.Fatalf("host reply to guest2 leaked to guest1; guest1 injections=%d", got)
	}

	if out, err := runE2ESayRaw(t, bin, stateDir, hostSession, "--to", guestNicknames[0], "--", "direct-to-guest-one"); err != nil || !strings.Contains(out, "sent to "+guestNicknames[0]) {
		t.Fatalf("host direct target say = %q err=%v", out, err)
	}
	_ = guest1OC.WaitUser(ctx)
	if out := runE2ESay(t, bin, stateDir, hostSession, "reply-after-explicit-target"); !strings.Contains(out, "sent to "+guestNicknames[0]) {
		t.Fatalf("explicit target did not update last speaker: %q", out)
	}
	_ = guest1OC.WaitUser(ctx)
	if got := guest2OC.UserCount(); got != 2 {
		t.Fatalf("direct host messages to guest1 leaked to guest2; guest2 injections=%d", got)
	}
	time.Sleep(250 * time.Millisecond)
	if got := hostOC.UserCount(); got != 2 {
		t.Fatalf("guest ACKs after host says were forwarded; host injections=%d", got)
	}

	for _, text := range guest1OC.AllUsers() {
		if strings.Contains(text, "HOST-TOKEN-TWO") || strings.Contains(text, "from-guest-two") || strings.Contains(text, guestNicknames[1]+":") {
			t.Fatalf("guest2 traffic leaked into guest1 OpenCode: %q", text)
		}
	}
	for _, text := range guest2OC.AllUsers() {
		if strings.Contains(text, "HOST-TOKEN-ONE") || strings.Contains(text, "from-guest-one") || strings.Contains(text, guestNicknames[0]+":") {
			t.Fatalf("guest1 traffic leaked into guest2 OpenCode: %q", text)
		}
	}

	stopE2EAgent(guestAgents[1])
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, err := runE2ESayRaw(t, bin, stateDir, hostSession)
		if err == nil && strings.Contains(out, guestNicknames[0]) && !strings.Contains(out, guestNicknames[1]) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	out, err := runE2ESayRaw(t, bin, stateDir, hostSession)
	if err != nil || !strings.Contains(out, guestNicknames[0]) || strings.Contains(out, guestNicknames[1]) {
		t.Fatalf("host roster after guest2 disconnect = %q err=%v", out, err)
	}
	if out, err := runE2ESayRaw(t, bin, stateDir, hostSession, "--to", guestNicknames[1], "--", "must not be sent"); err == nil || !strings.Contains(out, "unknown guest") {
		t.Fatalf("say to offline guest output=%q err=%v", out, err)
	}
	if out, err := exec.Command(bin, "help").CombinedOutput(); err != nil || !strings.Contains(string(out), "one host, many guests") {
		t.Fatalf("jkp help output=%q err=%v", out, err)
	}
	logCmd := exec.Command(bin, "log")
	logCmd.Env = append(os.Environ(), "JKP_ROOM_DIR="+stateDir, "OPENCODE_SESSION_ID="+hostSession)
	if out, err := logCmd.CombinedOutput(); err != nil {
		t.Fatalf("jkp log: %v\n%s", err, out)
	}
}

func controlGuestFile(nick string) string { return "agent-guest-" + nick + ".json" }

func buildE2EBinary(t *testing.T) string {
	t.Helper()
	root := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "jkp")
	build := exec.Command("go", "build", "-o", bin, "./cmd/jkp")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build jkp: %v\n%s", err, out)
	}
	return bin
}

func runE2ESayRaw(t *testing.T, bin, stateDir, session string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bin, append([]string{"say"}, args...)...)
	cmd.Env = append(os.Environ(), "JKP_ROOM_DIR="+stateDir, "OPENCODE_SESSION_ID="+session)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
