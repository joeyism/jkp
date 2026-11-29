// Package tailscale manages the public Funnel TCP exposure used by jkp. It
// does not modify tailnet policy or authentication settings.
package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

type Runner func(args ...string) ([]byte, error)

type Client struct {
	Run            Runner
	StartApp       func() error
	Sleep          func(time.Duration)
	StartupTimeout time.Duration
	CommandTimeout time.Duration
}

func (c *Client) run(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.commandTimeout())
	defer cancel()
	out, err := c.runContext(ctx, args...)
	if err != nil {
		return out, fmt.Errorf("tailscale %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (c *Client) commandTimeout() time.Duration {
	if c.CommandTimeout > 0 {
		return c.CommandTimeout
	}
	return 10 * time.Second
}

func (c *Client) runContext(ctx context.Context, args ...string) ([]byte, error) {
	if c.Run != nil {
		return c.Run(args...)
	}
	binary, err := exec.LookPath("tailscale")
	if err != nil {
		fallback := "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
		if info, statErr := os.Stat(fallback); statErr == nil && info.Mode()&0o111 != 0 {
			binary = fallback
		} else {
			return nil, fmt.Errorf("tailscale CLI not found on PATH or in the macOS app")
		}
	}
	return exec.CommandContext(ctx, binary, args...).CombinedOutput()
}

func (c *Client) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (c *Client) Status() (string, error) {
	status, err := c.readStatus()
	if err != nil {
		if startErr := c.startApp(); startErr != nil {
			out, upErr := c.run("up", "--json")
			if authURL := parseAuthURL(out); authURL != "" {
				return "", fmt.Errorf("Tailscale login required; open %s, then retry", authURL)
			}
			if upErr != nil {
				return "", fmt.Errorf("Tailscale is not running (%v); start its daemon or app: %w", startErr, upErr)
			}
		}
		status, err = c.waitForStatus()
		if err != nil {
			return "", err
		}
	}
	if status.BackendState != "Running" {
		if status.AuthURL != "" {
			return "", fmt.Errorf("Tailscale login required; open %s, then retry", status.AuthURL)
		}
		out, upErr := c.run("up", "--json")
		if authURL := parseAuthURL(out); authURL != "" {
			return "", fmt.Errorf("Tailscale login required; open %s, then retry", authURL)
		}
		if upErr != nil {
			return "", fmt.Errorf("start Tailscale with tailscale up (state %s): %w", status.BackendState, upErr)
		}
		status, err = c.waitForRunning()
		if err != nil {
			return "", err
		}
	}
	if status.BackendState != "Running" {
		return "", fmt.Errorf("Tailscale is not connected (state: %s)", status.BackendState)
	}
	name := strings.TrimSuffix(strings.TrimSpace(status.Self.DNSName), ".")
	if name == "" {
		return "", fmt.Errorf("Tailscale MagicDNS is unavailable; enable MagicDNS and HTTPS certificates")
	}
	return name, nil
}

func (c *Client) waitForStatus() (tailStatus, error) {
	timeout := c.StartupTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		status, err := c.readStatus()
		if err == nil {
			return status, nil
		}
		lastErr = err
		c.sleep(250 * time.Millisecond)
	}
	return tailStatus{}, fmt.Errorf("Tailscale daemon did not become available: %w", lastErr)
}

type tailStatus struct {
	BackendState string `json:"BackendState"`
	AuthURL      string `json:"AuthURL"`
	Self         struct {
		DNSName string `json:"DNSName"`
	} `json:"Self"`
}

func (c *Client) readStatus() (tailStatus, error) {
	out, err := c.run("status", "--json")
	if err != nil {
		return tailStatus{}, err
	}
	var status tailStatus
	if err := json.Unmarshal(out, &status); err != nil {
		return tailStatus{}, fmt.Errorf("parse tailscale status: %w", err)
	}
	return status, nil
}

func (c *Client) waitForRunning() (tailStatus, error) {
	timeout := c.StartupTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		status, err := c.readStatus()
		if err == nil {
			if status.BackendState == "Running" {
				return status, nil
			}
			if status.AuthURL != "" {
				return tailStatus{}, fmt.Errorf("Tailscale login required; open %s, then retry", status.AuthURL)
			}
			if status.BackendState == "NeedsLogin" || status.BackendState == "NeedsMachineAuth" {
				out, upErr := c.run("up", "--json")
				if authURL := parseAuthURL(out); authURL != "" {
					return tailStatus{}, fmt.Errorf("Tailscale login required; open %s, then retry", authURL)
				}
				if upErr != nil {
					return tailStatus{}, fmt.Errorf("Tailscale login required; run tailscale up: %w", upErr)
				}
				return tailStatus{}, fmt.Errorf("Tailscale login is required; run tailscale up and complete the browser sign-in")
			}
			lastErr = fmt.Errorf("Tailscale backend state is %s", status.BackendState)
		} else {
			lastErr = err
		}
		c.sleep(250 * time.Millisecond)
	}
	return tailStatus{}, fmt.Errorf("Tailscale did not become ready: %w", lastErr)
}

func (c *Client) startApp() error {
	if c.StartApp != nil {
		return c.StartApp()
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.commandTimeout())
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		if _, err := os.Stat("/Applications/Tailscale.app"); err != nil {
			return fmt.Errorf("install Tailscale first: %w", err)
		}
		out, err := exec.CommandContext(ctx, "open", "-g", "-j", "-a", "Tailscale").CombinedOutput()
		if err != nil {
			return fmt.Errorf("launch Tailscale app: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	case "linux":
		if _, err := exec.LookPath("systemctl"); err != nil {
			return fmt.Errorf("start the tailscaled service, then retry: systemctl is unavailable")
		}
		out, err := exec.CommandContext(ctx, "systemctl", "start", "tailscaled").CombinedOutput()
		if err != nil {
			return fmt.Errorf("start Tailscale service (you may need `sudo systemctl start tailscaled`): %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	default:
		return fmt.Errorf("start the Tailscale daemon, then retry")
	}
}

func parseAuthURL(out []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var value struct {
			AuthURL string `json:"AuthURL"`
		}
		if err := decoder.Decode(&value); err != nil {
			return ""
		}
		if value.AuthURL != "" {
			return value.AuthURL
		}
	}
}

func (c *Client) Funnel(publicPort, localPort int) error {
	if publicPort != 443 && publicPort != 8443 && publicPort != 10000 {
		return fmt.Errorf("Tailscale Funnel supports ports 443, 8443, and 10000")
	}
	if localPort < 1 || localPort > 65535 {
		return fmt.Errorf("invalid local TCP port")
	}
	_, err := c.run("funnel", "--bg", "--yes", fmt.Sprintf("--tls-terminated-tcp=%d", publicPort), "--proxy-protocol=2", fmt.Sprintf("tcp://127.0.0.1:%d", localPort))
	return err
}

func (c *Client) Off(mode string, port int) error {
	command := "serve"
	if mode == "public" || mode == "funnel" {
		command = "funnel"
	} else if mode != "tailscale" && mode != "serve" {
		return fmt.Errorf("unknown Tailscale exposure mode %q", mode)
	}
	_, err := c.run(command, fmt.Sprintf("--tls-terminated-tcp=%d", port), "off")
	return err
}
