package occlient

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/joey/jkp/internal/control"
)

// Service is a private registration for one live loopback daemon.
// Password must never be logged or sent to another endpoint.
type Service struct {
	URL      string `json:"url"`
	Password string `json:"password"`
	PID      int    `json:"pid"`
}

// ServiceFile resolves only the default registration or an explicit override.
func ServiceFile(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if path := strings.TrimSpace(getenv("JKP_OC_SERVICE_FILE")); path != "" {
		return path
	}
	state := strings.TrimSpace(getenv("XDG_STATE_HOME"))
	if state == "" {
		home := strings.TrimSpace(getenv("HOME"))
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "opencode", "service.json")
}

// LoadService validates a registration before exposing its credentials.
func LoadService(path string) (Service, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Service{}, err
	}
	var s Service
	if err := json.Unmarshal(data, &s); err != nil {
		return Service{}, fmt.Errorf("parse OpenCode service registration: %w", err)
	}
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || s.Password == "" || s.PID <= 0 {
		return Service{}, fmt.Errorf("OpenCode service registration is incomplete or invalid")
	}
	ip := net.ParseIP(u.Hostname())
	if !strings.EqualFold(u.Hostname(), "localhost") && (ip == nil || !ip.IsLoopback()) {
		return Service{}, fmt.Errorf("OpenCode service registration is not loopback-only")
	}
	if !control.IsProcessAlive(s.PID) {
		return Service{}, fmt.Errorf("OpenCode shared service process is not running")
	}
	s.URL = strings.TrimRight(s.URL, "/")
	return s, nil
}

// EnvironmentPassword preserves the current and legacy environment names.
func EnvironmentPassword(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	for _, key := range []string{"OPENCODE_PASSWORD", "OPENCODE_SERVER_PASSWORD", "JKP_OC_PASSWORD"} {
		if value := getenv(key); value != "" {
			return value
		}
	}
	return ""
}
