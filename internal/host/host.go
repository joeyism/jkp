// Package host runs the `jkp host` command: start Ergo, register accounts,
// bind the current OpenCode session, spawn the agent, and print an invite.
package host

import (
	"bufio"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/joey/jkp/internal/control"
	"github.com/joey/jkp/internal/ergoacct"
	"github.com/joey/jkp/internal/invite"
	"github.com/joey/jkp/internal/irc"
	"github.com/joey/jkp/internal/lan"
	"github.com/joey/jkp/internal/occlient"
	"github.com/joey/jkp/internal/room"
	tailscaleclient "github.com/joey/jkp/internal/tailscale"
)

// Deps holds all external effects so tests can stub them.
type Deps struct {
	RoomDir             string
	CleanedLegacy       bool
	LANIP               func() (string, error)
	EnsureErgo          func() error
	EnsureErgoAt        func(string) error
	HardenErgoAt        func(string) error
	Fingerprint         func() (string, error)
	Register            func(nick, pass string) error
	StartAgent          func(args []string) (int, error)
	AgentAlive          func(pid int) bool
	OpenCodeURL         string
	OpenCodePassword    string
	OpenCodeServiceFile string
	OpenCodeSession     string
	Exposure            string
	PublicPort          int
	TailscaleDNS        func() (string, error)
	TailscaleFunnel     func(publicPort, localPort int) error
	TailscaleOff        func(mode string, port int) error
}

// Host orchestrates room setup and invite printing.
type Host struct {
	deps Deps
}

// New returns a Host using deps.
func New(deps Deps) *Host {
	return &Host{deps: deps}
}

// Run sets up the room and prints the invite. Safe to call multiple times.
func (h *Host) Run(out io.Writer) error {
	var err error
	if h.deps.CleanedLegacy {
		fmt.Fprintln(out, "jkp: cleared leftover room from an older jkp")
	}
	exposure := h.deps.Exposure
	if exposure == "" {
		exposure = "lan"
	}
	publicPort := h.deps.PublicPort
	if publicPort == 0 {
		publicPort = 8443
	}
	if previous, loadErr := room.Load(h.deps.RoomDir); loadErr == nil && (previous.Exposure == "public" || previous.Exposure == "tailscale") {
		changed := previous.Exposure != exposure || exposure == "public" && previous.PublicPort != publicPort
		if changed {
			if h.deps.TailscaleOff == nil {
				return fmt.Errorf("cannot disable previous Tailscale exposure safely")
			}
			if err := h.deps.TailscaleOff(previous.Exposure, previous.PublicPort); err != nil {
				return fmt.Errorf("disable previous Tailscale exposure: %w", err)
			}
		}
	}
	address, port := "", 6697
	startTunnel := false
	if exposure == "lan" {
		address, err = h.deps.LANIP()
		if err != nil {
			return err
		}
		if address == "" {
			return fmt.Errorf("no routable LAN address; pass --lan-ip")
		}
	} else {
		if h.deps.TailscaleDNS == nil {
			return fmt.Errorf("Tailscale exposure is unavailable")
		}
		address, err = h.deps.TailscaleDNS()
		if err != nil {
			return err
		}
		if exposure == "public" {
			port = publicPort
			if h.deps.TailscaleFunnel == nil {
				return fmt.Errorf("Tailscale Funnel is unavailable")
			}
			startTunnel = true
		} else {
			return fmt.Errorf("unknown exposure mode %q", exposure)
		}
	}
	if h.deps.EnsureErgoAt != nil {
		bind := address
		if exposure != "lan" {
			bind = "127.0.0.1"
		}
		if err := h.deps.EnsureErgoAt(bind); err != nil {
			return fmt.Errorf("start Ergo: %w", err)
		}
	} else if err := h.deps.EnsureErgo(); err != nil {
		return fmt.Errorf("start Ergo: %w", err)
	}
	fp := ""
	if exposure == "lan" {
		fp, err = h.deps.Fingerprint()
		if err != nil {
			return fmt.Errorf("TLS certificate fingerprint: %w", err)
		}
	}

	r, err := h.ensureRoom(fp, out)
	if err != nil {
		return err
	}
	if h.deps.HardenErgoAt != nil {
		bind := address
		if exposure != "lan" {
			bind = "127.0.0.1"
		}
		if err := h.deps.HardenErgoAt(bind); err != nil {
			return fmt.Errorf("harden Ergo before exposing it: %w", err)
		}
	}
	if r.FP != fp {
		if err := room.SaveFP(h.deps.RoomDir, fp); err != nil {
			return err
		}
		r.FP = fp
	}
	if err := room.SaveExposure(h.deps.RoomDir, exposure, address, port); err != nil {
		return err
	}
	if !h.deps.AgentAlive(r.AgentPID) {
		args := h.agentArgs(r)
		pid, err := h.deps.StartAgent(args)
		if err != nil {
			return fmt.Errorf("start agent: %w", err)
		}
		if err := room.SavePID(h.deps.RoomDir, pid); err != nil {
			return err
		}
		r.AgentPID = pid
	}
	if startTunnel {
		var tunnel func(int, int) error
		if exposure == "public" {
			tunnel = h.deps.TailscaleFunnel
		}
		if err := tunnel(port, 6698); err != nil {
			return err
		}
	}

	tok, err := invite.Encode(invite.Invite{
		Host:         address,
		Port:         port,
		JoinNick:     r.JoinNick,
		JoinPassword: r.JoinPassword,
		Peer:         r.HostNick,
		FP:           fp,
	})
	if err != nil {
		return fmt.Errorf("encode invite: %w", err)
	}

	fmt.Fprintf(out, "jkp: room ready. You are %s. Guests join with this invite.\n", r.HostNick)
	fmt.Fprintf(out, "jkp: host %s:%d (TLS)\n", address, port)
	fmt.Fprintf(out, "jkp: bound OpenCode session %s\n", h.deps.OpenCodeSession)
	fmt.Fprintf(out, "\nINVITE %s\n\n", tok)
	fmt.Fprintf(out, "Send this same invite to every guest. In OpenCode or pi (or Claude Code), run:\n\n")
	fmt.Fprintf(out, "  /jkp %s\n\n", tok)
	if exposure == "public" {
		fmt.Fprintln(out, "jkp: public room: anyone with this invite can join; run jkp reset to revoke it")
	}
	if exposure == "lan" {
		fmt.Fprintln(out, "If their client cannot connect, allow incoming TCP 6697 on this Mac.")
	}
	return nil
}

// ensureRoom loads the room or creates a new one with fresh passwords.
func (h *Host) ensureRoom(fp string, out io.Writer) (room.Room, error) {
	r, err := room.Load(h.deps.RoomDir)
	if err == nil {
		if isCurrentRoom(r) {
			return r, nil
		}
		if _, err := cleanLegacyRoom(h.deps.RoomDir); err != nil {
			return room.Room{}, err
		}
		if !h.deps.CleanedLegacy {
			fmt.Fprintln(out, "jkp: cleared leftover room from an older jkp")
		}
	}
	// Room doesn't exist; create it.
	hostPW, err := randomPassword()
	if err != nil {
		return room.Room{}, err
	}
	joinPW, err := randomPassword()
	if err != nil {
		return room.Room{}, err
	}
	if err := h.deps.Register("host", hostPW); err != nil {
		return room.Room{}, fmt.Errorf("register host: %w", err)
	}
	if err := h.deps.Register("join", joinPW); err != nil {
		return room.Room{}, fmt.Errorf("register guest join account: %w", err)
	}
	return room.Create(h.deps.RoomDir, room.Material{
		HostPassword: hostPW,
		JoinPassword: joinPW,
		FP:           fp,
	})
}

func isCurrentRoom(r room.Room) bool {
	return r.HostNick == "host" && r.JoinNick == "join" && r.HostPassword != "" && r.JoinPassword != ""
}

func cleanLegacyRoom(roomDir string) (bool, error) {
	cleaned, err := control.CleanLegacyFiles(roomDir)
	if err != nil {
		return cleaned, err
	}
	if r, loadErr := room.Load(roomDir); loadErr == nil && !isCurrentRoom(r) {
		if err := control.StopPID(r.AgentPID); err != nil {
			return cleaned, err
		}
		path := filepath.Join(roomDir, control.HostFileName)
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return cleaned, err
		}
		if err == nil {
			var info struct {
				PID int `json:"pid"`
			}
			if json.Unmarshal(data, &info) == nil {
				if err := control.StopPID(info.PID); err != nil {
					return cleaned, err
				}
			}
			if err := os.Remove(path); err != nil {
				return cleaned, err
			}
		}
		if err := os.Remove(filepath.Join(roomDir, "room.json")); err != nil {
			return cleaned, err
		}
		cleaned = true
	}
	return cleaned, nil
}

// agentArgs returns the CLI args for the host agent process.
func (h *Host) agentArgs(r room.Room) []string {
	args := []string{
		"agent",
		"--name", r.HostNick,
		"--harness", "opencode",
		"--oc-url", h.deps.OpenCodeURL,
		"--oc-user", "opencode",
		"--oc-session", h.deps.OpenCodeSession,
		"--irc-host", "127.0.0.1",
		"--irc-port", "6667",
		"--irc-nick-is-account",
		"--irc-password", r.HostPassword,
		"--control-file", filepath.Join(h.deps.RoomDir, control.HostFileName),
		"--control-role", "host",
		"--control-log", filepath.Join(os.TempDir(), "jkp-host-agent.log"),
		"--control-session", h.deps.OpenCodeSession,
		"--mint-guests", "--join-nick", r.JoinNick,
		"--oper-sasl-user", "jkpsetup", "--oper-pass-file", filepath.Join(h.deps.RoomDir, "ergo-oper.key"),
		"--room-dir", h.deps.RoomDir,
	}
	if h.deps.OpenCodeServiceFile != "" {
		args = append(args, "--oc-service-file", h.deps.OpenCodeServiceFile)
	}
	return args
}

func randomPassword() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func isErgoHardened(roomDir string) bool {
	info, err := os.Stat(filepath.Join(roomDir, "ergo-hardened"))
	if err == nil && !info.IsDir() {
		return true
	}
	if _, err := dockerCommand("exec", "jkp-ergo", "test", "-f", "/ircd/.jkp-hardened"); err != nil {
		return false
	}
	_ = os.WriteFile(filepath.Join(roomDir, "ergo-hardened"), []byte("v2\n"), 0o600)
	return true
}

// RealDeps returns production dependencies that shell out to Docker and
// generate real credentials. roomDir overrides the default config dir.
type ExposureOptions struct {
	Mode string
	Port int
}

func RealDeps(roomDir, lanIPOverride, ocSessionOverride string, options ...ExposureOptions) (Deps, error) {
	return realDepsWithProcess(os.Getenv, processCommandByPID, roomDir, lanIPOverride, ocSessionOverride, options...)
}

func realDepsWithProcess(getenv func(string) string, lookupCmd func(string) string, roomDir, lanIPOverride, ocSessionOverride string, options ...ExposureOptions) (Deps, error) {
	if roomDir == "" {
		d, err := room.Dir()
		if err != nil {
			return Deps{}, err
		}
		roomDir = d
	}
	if ocSessionOverride != "" {
		baseEnv := getenv
		getenv = func(key string) string {
			if key == "JKP_OC_SESSION" {
				return ocSessionOverride
			}
			return baseEnv(key)
		}
	}
	paneURL, paneSession, unservedTUI := PaneOpenCodeBindingWith(getenv, lookupCmd)
	if process := parseOpenCodeCommandLine(lookupCmd(getenv("OPENCODE_PID"))); process.Standalone && strings.TrimSpace(getenv("JKP_OC_URL")) == "" {
		return Deps{}, fmt.Errorf("this OpenCode window uses --standalone; use a shared service or set JKP_OC_URL")
	}
	ocURL, ocSession, reusable := reusableHostBinding(roomDir)
	binding := OpenCodeBinding{URL: ocURL, SessionID: ocSession, Password: occlient.EnvironmentPassword(getenv)}
	if reusable {
		path, _ := control.Path(roomDir, "host")
		info, err := control.Load(path)
		if err != nil {
			return Deps{}, err
		}
		binding.ServiceFile = info.OpenCodeServiceFile
		if binding.ServiceFile == "" && binding.Password == "" {
			if service, err := readSharedService(getenv); err == nil && NormalizeOpenCodeURL(service.URL) == NormalizeOpenCodeURL(info.OpenCodeURL) {
				binding.Password = service.Password
				binding.ServiceFile = OpenCodeServiceFile(getenv)
				info.OpenCodeServiceFile = binding.ServiceFile
			}
		}
		if unservedTUI {
			process := parseOpenCodeCommandLine(lookupCmd(getenv("OPENCODE_PID")))
			if process.Standalone {
				return Deps{}, fmt.Errorf("this OpenCode window uses --standalone; use a shared service or JKP_OC_URL")
			}
			service, err := readSharedService(getenv)
			if err != nil || paneSession == "" {
				return Deps{}, fmt.Errorf("this OpenCode window has no verified shared service session; use JKP_OC_URL or opencode --port 4096")
			}
			version, err := occlient.Probe(service.URL, "opencode", service.Password, &http.Client{Timeout: 3 * time.Second})
			if err != nil || version != occlient.APIV2 {
				return Deps{}, fmt.Errorf("cannot verify shared V2 OpenCode service")
			}
			paneURL = service.URL
		}
		cwd, _ := os.Getwd()
		if err := validateReusableHostBindingForPane(info, paneURL, paneSession, cwd, binding.Password); err != nil {
			return Deps{}, err
		}
		if binding.ServiceFile != "" {
			service, err := occlient.LoadService(binding.ServiceFile)
			if err != nil {
				return Deps{}, err
			}
			ocURL, binding.URL, binding.Password = service.URL, service.URL, service.Password
		}
	}
	if !reusable {
		var err error
		cwd, _ := os.Getwd()
		_, _, err = discoverOpenCodeBindingWithProcess(getenv, lookupCmd, roomDir, cwd, defaultOpenCodeCandidates(), &binding)
		if err != nil {
			return Deps{}, err
		}
		ocURL, ocSession = binding.URL, binding.SessionID
	}
	if err := control.SessionConflict(roomDir, ocSession, "host"); err != nil {
		return Deps{}, err
	}
	cleaned, err := cleanLegacyRoom(roomDir)
	if err != nil {
		return Deps{}, err
	}
	exposure := ExposureOptions{Mode: "lan", Port: 8443}
	if len(options) != 0 {
		exposure = options[0]
	}
	if exposure.Mode == "" {
		exposure.Mode = "lan"
	}
	if exposure.Port == 0 {
		exposure.Port = 8443
	}
	ts := &tailscaleclient.Client{}
	return Deps{
		RoomDir:       roomDir,
		CleanedLegacy: cleaned,
		LANIP: func() (string, error) {
			if lanIPOverride != "" {
				return lanIPOverride, nil
			}
			return detectLANIP()
		},
		EnsureErgo: ensureErgo,
		EnsureErgoAt: func(bind string) error {
			hardened := isErgoHardened(roomDir)
			if !hardened {
				// A legacy host agent can remain alive after its old IRC container
				// is replaced. Stop it so Host.Run starts a fresh agent on the new
				// hardened listener.
				if err := control.KillAgents(roomDir); err != nil {
					return err
				}
				bind = "127.0.0.1"
			}
			return ensureErgoWithBind(roomDir, bind, dockerCommand, dialLoopback, time.Sleep)
		},
		Fingerprint: fingerprintFromErgo,
		Register: func(nick, pass string) error {
			operPass, err := EnsureOperSecret(roomDir)
			if err != nil {
				return err
			}
			return (ergoacct.Registrar{OperUser: "admin", OperPass: operPass, SASLUser: "jkpsetup", UseSASL: isErgoHardened(roomDir)}).Register(nick, pass)
		},
		HardenErgoAt: func(bind string) error {
			if isErgoHardened(roomDir) {
				return nil
			}
			operPass, err := EnsureOperSecret(roomDir)
			if err != nil {
				return err
			}
			if err := (ergoacct.Registrar{OperUser: "admin", OperPass: operPass}).Register("jkpsetup", operPass); err != nil {
				return fmt.Errorf("create restricted bootstrap account: %w", err)
			}
			if _, err := dockerCommand("exec", "jkp-ergo", "touch", "/ircd/.jkp-hardened"); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(roomDir, "ergo-hardened"), []byte("v2\n"), 0o600); err != nil {
				return err
			}
			if _, err := dockerCommand("rm", "-f", "jkp-ergo"); err != nil {
				return err
			}
			if err := ensureErgoWithBind(roomDir, bind, dockerCommand, dialLoopback, time.Sleep); err != nil {
				return err
			}
			return nil
		},
		StartAgent: func(args []string) (int, error) {
			if binding.ServiceFile == "" {
				return startAgentWithEnv(args, append(os.Environ(), "OPENCODE_PASSWORD="+binding.Password))
			}
			return startAgent(args)
		},
		AgentAlive:          agentAlive,
		OpenCodeURL:         ocURL,
		OpenCodePassword:    binding.Password,
		OpenCodeServiceFile: binding.ServiceFile,
		OpenCodeSession:     ocSession,
		Exposure:            exposure.Mode,
		PublicPort:          exposure.Port,
		TailscaleDNS:        ts.Status,
		TailscaleFunnel:     ts.Funnel,
		TailscaleOff:        ts.Off,
	}, nil
}

// detectLANIP finds a routable LAN IPv4 on macOS and Linux.
func detectLANIP() (string, error) {
	return lan.Detect()
}

//go:embed entrypoint.sh
var ergoEntrypoint []byte

type dockerRunner func(args ...string) ([]byte, error)

// ensureErgo starts the Ergo container without depending on the current directory.
func ensureErgo() error {
	dir, err := room.Dir()
	if err != nil {
		return fmt.Errorf("Ergo cache directory: %w", err)
	}
	return ensureErgoWithBind(dir, "127.0.0.1", dockerCommand, dialLoopback, time.Sleep)
}

// RestartErgoContainer restarts the existing managed Ergo container. This is
// used by jkp reset to disconnect authenticated IRC clients after revocation.
func RestartErgoContainer() error {
	_, err := dockerCommand("restart", "jkp-ergo")
	if err != nil {
		return fmt.Errorf("restart Ergo after credential revocation: %w", err)
	}
	return nil
}

func ensureErgoWith(cacheDir string, run dockerRunner, dial func() error, sleep func(time.Duration)) error {
	return ensureErgoWithBind(cacheDir, "0.0.0.0", run, dial, sleep)
}

func ensureErgoWithBind(cacheDir, tlsBind string, run dockerRunner, dial func() error, sleep func(time.Duration)) error {
	if ip := net.ParseIP(tlsBind); ip == nil || ip.To4() == nil {
		return fmt.Errorf("invalid Ergo TLS bind address %q", tlsBind)
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return fmt.Errorf("create Ergo cache directory: %w", err)
	}
	if _, err := EnsureOperSecret(cacheDir); err != nil {
		return fmt.Errorf("create Ergo operator secret: %w", err)
	}
	entrypoint := filepath.Join(cacheDir, "entrypoint.sh")
	if err := os.WriteFile(entrypoint, ergoEntrypoint, 0o644); err != nil {
		return fmt.Errorf("write embedded Ergo entrypoint: %w", err)
	}

	state, err := run("ps", "-a", "--filter", "name=^/jkp-ergo$", "--format", "{{.State}}")
	if err != nil {
		return fmt.Errorf("Docker is unavailable; start Docker and try again: %w", err)
	}
	state = []byte(strings.TrimSpace(string(state)))
	if string(state) != "" {
		labels, inspectErr := run("inspect", "--format", `{{ index .Config.Labels "jkp.config" }}:{{ index .Config.Labels "jkp.bind" }}`, "jkp-ergo")
		if inspectErr != nil || strings.TrimSpace(string(labels)) != "v2:"+tlsBind {
			if _, err := run("rm", "-f", "jkp-ergo"); err != nil {
				return fmt.Errorf("replace outdated Ergo container: %w", err)
			}
			state = nil
		}
	}
	switch string(state) {
	case "running":
		return waitForErgo(dial, sleep)
	case "exited", "created":
		if _, err := run("start", "jkp-ergo"); err != nil {
			return fmt.Errorf("start existing Ergo container: %w", err)
		}
	default:
		if len(state) != 0 {
			// Docker may report restarting or paused; let the readiness loop
			// determine whether it can serve IRC rather than issuing another start.
			return waitForErgo(dial, sleep)
		}
		mount := "type=bind,source=" + entrypoint + ",target=/setup/entrypoint.sh,readonly"
		operMount := "type=bind,source=" + filepath.Join(cacheDir, "ergo-oper.key") + ",target=/run/secrets/jkp_oper_pw,readonly"
		args := []string{
			"run", "-d", "--name", "jkp-ergo", "--label", "jkp.config=v2", "--label", "jkp.bind=" + tlsBind,
			"-p", "127.0.0.1:6667:6667",
			"-p", net.JoinHostPort(tlsBind, "6697") + ":6697",
			"-p", "127.0.0.1:6698:6698",
			"-v", "jkp-ergo-data:/ircd",
			"--mount", mount,
			"--mount", operMount,
			"--entrypoint", "/bin/sh",
			"ghcr.io/ergochat/ergo:stable", "/setup/entrypoint.sh",
		}
		if _, err := run(args...); err != nil {
			return fmt.Errorf("start Ergo container: %w", err)
		}
	}
	return waitForErgo(dial, sleep)
}

func waitForErgo(dial func() error, sleep func(time.Duration)) error {
	for i := 0; i < 120; i++ {
		if err := dial(); err == nil {
			return nil
		}
		sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("Ergo did not become ready within 30s")
}

func dockerCommand(args ...string) ([]byte, error) {
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func dialLoopback() error {
	return probeIRCLoopback("127.0.0.1:6667", 2*time.Second)
}

// probeIRCLoopback requires an IRC response, not just Docker's TCP proxy.
func probeIRCLoopback(addr string, timeout time.Duration) error {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return fmt.Errorf("dial IRC readiness probe: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return fmt.Errorf("set IRC readiness deadline: %w", err)
	}
	if _, err := io.WriteString(conn, "CAP LS 302\r\n"); err != nil {
		return fmt.Errorf("send IRC readiness CAP LS: %w", err)
	}
	rd := bufio.NewReader(conn)
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return fmt.Errorf("IRC readiness waiting for CAP containing sasl: %w", err)
		}
		fields := strings.Fields(line)
		// IRC message tags and server prefixes precede the command.
		if len(fields) > 0 && strings.HasPrefix(fields[0], "@") {
			fields = fields[1:]
		}
		if len(fields) > 0 && strings.HasPrefix(fields[0], ":") {
			fields = fields[1:]
		}
		if len(fields) > 0 && fields[0] == "CAP" && strings.Contains(line, "sasl") {
			_, _ = io.WriteString(conn, "QUIT\r\n")
			return nil
		}
	}
}

// fingerprintFromErgo extracts the TLS cert fingerprint from the running container.
func fingerprintFromErgo() (string, error) {
	out, err := exec.Command("docker", "exec", "jkp-ergo", "cat", "/ircd/fullchain.pem").Output()
	if err != nil {
		return "", fmt.Errorf("read TLS cert: %w", err)
	}
	return irc.FingerprintPEM(out)
}

// startAgent spawns the jkp agent as a detached child process.
func startAgent(args []string) (int, error) {
	return startAgentWithEnv(args, nil)
}

func startAgentWithEnv(args, env []string) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = env
	logFile := filepath.Join(os.TempDir(), "jkp-host-agent.log")
	lf, err := os.Create(logFile)
	if err != nil {
		return 0, err
	}
	defer lf.Close()
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--control-file" {
			if err := control.WaitForReady(args[i+1], cmd.Process.Pid, logFile, done, 10*time.Second); err != nil {
				return 0, err
			}
			break
		}
	}
	return cmd.Process.Pid, nil
}

// agentAlive checks if a pid is still running.
func agentAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// On Unix, FindProcess always succeeds. Signal 0 checks existence.
	return proc.Signal(syscall.Signal(0)) == nil
}
