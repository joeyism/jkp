//go:build integration

package integration

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/joey/jkp/internal/ergoacct"
	"github.com/joey/jkp/internal/irc"
	"github.com/joey/jkp/internal/protocol"
)

func TestHardenedErgoRejectsAnonymousAndPreservesAuthenticatedIdentity(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("Docker is unavailable")
	}
	if out, err := exec.Command("docker", "info").CombinedOutput(); err != nil {
		t.Skipf("Docker daemon unavailable: %s", strings.TrimSpace(string(out)))
	}
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	secretDir := t.TempDir()
	secret := "integration-" + randomSuffix(t)
	secretPath := filepath.Join(secretDir, "ergo-oper.key")
	if err := os.WriteFile(secretPath, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}

	container := "jkp-secure-test-" + randomSuffix(t)
	volume := container + "-data"
	dockerTest(t, "volume", "create", volume)
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", container).Run()
		_ = exec.Command("docker", "volume", "rm", "-f", volume).Run()
	})

	ircPort, tlsPort, proxyPort := freeTCPPort(t), freeTCPPort(t), freeTCPPort(t)
	launch := func() {
		dockerTest(t, "run", "-d", "--name", container,
			"-p", fmt.Sprintf("127.0.0.1:%d:6667", ircPort),
			"-p", fmt.Sprintf("127.0.0.1:%d:6697", tlsPort),
			"-p", fmt.Sprintf("127.0.0.1:%d:6698", proxyPort),
			"-v", volume+":/ircd",
			"--mount", "type=bind,source="+filepath.Join(root, "internal", "host", "entrypoint.sh")+",target=/setup/entrypoint.sh,readonly",
			"--mount", "type=bind,source="+secretPath+",target=/run/secrets/jkp_oper_pw,readonly",
			"--entrypoint", "/bin/sh", "ghcr.io/ergochat/ergo:stable", "/setup/entrypoint.sh")
	}
	launch() // isolated bootstrap configuration, all host ports loopback-only
	waitErgoRegistration(t, fmt.Sprintf("127.0.0.1:%d", ircPort))

	bootstrap := ergoacct.Registrar{Addr: fmt.Sprintf("127.0.0.1:%d", ircPort), OperUser: "admin", OperPass: secret}
	for _, user := range []struct{ nick, password string }{{"host", "host-secret"}, {"join", "join-secret"}, {"owner", "owner-secret"}} {
		nick, password := user.nick, user.password
		if err := bootstrap.Register(nick, password); err != nil {
			logs, _ := exec.Command("docker", "logs", container).CombinedOutput()
			config, _ := exec.Command("docker", "exec", container, "cat", "/ircd/ircd.yaml").CombinedOutput()
			t.Fatalf("bootstrap register %s: %v\nErgo logs:\n%s\nGenerated config:\n%s", nick, err, logs, config)
		}
	}
	if err := bootstrap.Register("temporary", "temporary-secret"); err != nil {
		t.Fatalf("register temporary account: %v", err)
	}
	if err := bootstrap.Erase("temporary"); err != nil {
		t.Fatalf("erase temporary account: %v", err)
	}
	if err := bootstrap.Erase("temporary"); err != nil {
		t.Fatalf("repeat account erase should be idempotent: %v", err)
	}
	if err := bootstrap.Register("jkpsetup", secret); err != nil {
		t.Fatalf("bootstrap operator login: %v", err)
	}

	dockerTest(t, "exec", container, "touch", "/ircd/.jkp-hardened")
	dockerTest(t, "rm", "-f", container)
	launch() // hardened configuration generated from the persistent marker
	waitErgoTLS(t, fmt.Sprintf("127.0.0.1:%d", tlsPort))
	weakOper := ergoacct.Registrar{Addr: fmt.Sprintf("127.0.0.1:%d", ircPort), OperUser: "admin", OperPass: "jkp-test-oper-pw", SASLUser: "jkpsetup", SASLPass: secret, UseSASL: true}
	if err := weakOper.Register("must-not-register", "unused"); err == nil || !strings.Contains(err.Error(), "Ergo OPER failed") {
		t.Fatalf("known test operator password should fail: %v", err)
	}

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", ircPort), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = fmt.Fprint(conn, "NICK anonymous\r\nUSER anonymous 0 * :anonymous\r\n")
	var response strings.Builder
	reader := bufio.NewReader(conn)
	for {
		line, readErr := reader.ReadString('\n')
		response.WriteString(line)
		if readErr != nil || strings.Contains(line, " 001 ") {
			break
		}
	}
	_ = conn.Close()
	if strings.Contains(response.String(), " 001 ") {
		t.Fatalf("anonymous IRC registration succeeded: %s", response.String())
	}

	certPEM, err := exec.Command("docker", "exec", container, "cat", "/ircd/fullchain.pem").Output()
	if err != nil {
		t.Fatal(err)
	}
	fp, err := irc.FingerprintPEM(certPEM)
	if err != nil {
		t.Fatal(err)
	}
	hostClient := irc.NewRealClient(irc.RealConfig{Host: "127.0.0.1", Port: tlsPort, TLS: true, CertFP: fp,
		Nick: "host", Account: "host", Password: "host-secret", NickIsAuthenticatedAccount: true})
	if err := hostClient.Connect(context.Background()); err != nil {
		t.Fatalf("connect authenticated host: %v", err)
	}
	defer hostClient.Disconnect()

	ownerClient := irc.NewRealClient(irc.RealConfig{Host: "127.0.0.1", Port: proxyPort,
		Nick: "owner", Account: "owner", Password: "owner-secret", NickIsAuthenticatedAccount: true}).WithDial(func() (net.Conn, error) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", proxyPort), 3*time.Second)
		if err != nil {
			return nil, err
		}
		if _, err := c.Write(proxyV2LocalHeader()); err != nil {
			_ = c.Close()
			return nil, err
		}
		return c, nil
	})
	if err := ownerClient.Connect(context.Background()); err != nil {
		t.Fatalf("connect through PROXY v2 listener: %v", err)
	}
	defer ownerClient.Disconnect()
	if err := ownerClient.Send(protocol.OutboundMessage{ID: "owner-probe", EndpointID: "owner", Kind: protocol.KindDM, Target: "host", Body: "authenticated owner", InReplyTo: "owner-probe"}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-hostClient.Events():
		if ev.Sender.Account != "owner" || ev.Sender.Nick != "owner" || ev.Body != "authenticated owner" {
			t.Fatalf("inbound identity = %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("host did not receive authenticated owner message with account-tag")
	}
}

func dockerTest(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out))
}

func waitErgoRegistration(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			_ = c.SetDeadline(time.Now().Add(time.Second))
			_, _ = fmt.Fprint(c, "NICK bootstrap\r\nUSER bootstrap 0 * :test\r\n")
			reader := bufio.NewReader(c)
			for {
				line, readErr := reader.ReadString('\n')
				if strings.Contains(line, " 001 ") {
					_ = c.Close()
					return
				}
				if readErr != nil {
					break
				}
			}
			_ = c.Close()
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("Ergo did not complete IRC registration on %s", addr)
}

func waitErgoTLS(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12})
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("Ergo TLS listener did not become ready on %s", addr)
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

func proxyV2LocalHeader() []byte {
	return []byte{
		'\r', '\n', '\r', '\n', 0, '\r', '\n', 'Q', 'U', 'I', 'T', '\n',
		0x21, 0x11, 0, 12,
		127, 0, 0, 1, 127, 0, 0, 1,
		0x30, 0x39, 0x1a, 0x2a,
	}
}
