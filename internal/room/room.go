// Package room persists the material for one LAN collaboration room: the host
// and shared guest-join SASL passwords plus the pinned TLS fingerprint. The file is created
// once by `jkp host` and reprinted on every invocation so guests can always
// paste a fresh invite. It lives in the user config directory, mode 0600.
package room

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const MaxRoomGuests = 64

// Material holds the inputs needed to create a room.
type Material struct {
	HostPassword string
	JoinPassword string
	FP           string
	Exposure     string
	PublicHost   string
	PublicPort   int
}

// Room is the persisted state of one collaboration room.
type Room struct {
	HostNick     string    `json:"host_nick"`
	HostPassword string    `json:"host_password"`
	JoinNick     string    `json:"join_nick"`
	JoinPassword string    `json:"join_password"`
	FP           string    `json:"fp"`
	Exposure     string    `json:"exposure,omitempty"`
	PublicHost   string    `json:"public_host,omitempty"`
	PublicPort   int       `json:"public_port,omitempty"`
	OwnerEnabled bool      `json:"owner_enabled,omitempty"`
	IRCUsers     []string  `json:"irc_users,omitempty"`
	MintedGuests []string  `json:"minted_guests,omitempty"`
	AgentPID     int       `json:"agent_pid"`
	Created      time.Time `json:"created"`
}

// Create writes a new room.json in dir. It fails if the file already exists.
func Create(dir string, m Material) (Room, error) {
	path := filepath.Join(dir, "room.json")
	if _, err := os.Stat(path); err == nil {
		return Room{}, fmt.Errorf("room already exists at %s", path)
	}
	r := Room{
		HostNick:     "host",
		HostPassword: m.HostPassword,
		JoinNick:     "join",
		JoinPassword: m.JoinPassword,
		FP:           m.FP,
		Exposure:     m.Exposure,
		PublicHost:   m.PublicHost,
		PublicPort:   m.PublicPort,
		Created:      time.Now().UTC(),
	}
	if err := write(dir, r); err != nil {
		return Room{}, err
	}
	return r, nil
}

// Load reads room.json from dir.
func Load(dir string) (Room, error) {
	b, err := os.ReadFile(filepath.Join(dir, "room.json"))
	if err != nil {
		return Room{}, fmt.Errorf("read room: %w", err)
	}
	var r Room
	if err := json.Unmarshal(b, &r); err != nil {
		return Room{}, fmt.Errorf("parse room: %w", err)
	}
	return r, nil
}

// SaveFP updates only the fingerprint and pid, leaving passwords untouched.
func SaveFP(dir string, fp string) error {
	r, err := Load(dir)
	if err != nil {
		return err
	}
	r.FP = fp
	return write(dir, r)
}

// SaveExposure records the active network endpoint for the current room.
func SaveExposure(dir, exposure, host string, port int) error {
	r, err := Load(dir)
	if err != nil {
		return err
	}
	r.Exposure, r.PublicHost, r.PublicPort = exposure, host, port
	return write(dir, r)
}

// SetOwnerEnabled records whether the dedicated owner IRC login is active.
func SetOwnerEnabled(dir string, enabled bool) error {
	r, err := Load(dir)
	if err != nil {
		return err
	}
	r.OwnerEnabled = enabled
	return write(dir, r)
}

// AddIRCUser adds a human guest account to the persisted room inventory.
func AddIRCUser(dir, account string) error {
	r, err := Load(dir)
	if err != nil {
		return err
	}
	for _, existing := range r.IRCUsers {
		if existing == account {
			return nil
		}
	}
	r.IRCUsers = append(r.IRCUsers, account)
	return write(dir, r)
}

// RemoveIRCUser removes a human guest account from the persisted room inventory.
func RemoveIRCUser(dir, account string) error {
	r, err := Load(dir)
	if err != nil {
		return err
	}
	users := r.IRCUsers[:0]
	for _, existing := range r.IRCUsers {
		if existing != account {
			users = append(users, existing)
		}
	}
	r.IRCUsers = users
	return write(dir, r)
}

// IRCUsers returns a copy of the current human account inventory and owner flag.
func IRCUsers(dir string) ([]string, bool, error) {
	r, err := Load(dir)
	if err != nil {
		return nil, false, err
	}
	return append([]string(nil), r.IRCUsers...), r.OwnerEnabled, nil
}

// AddMintedGuest records a uniquely minted jkp agent account for later
// authorization and revocation.
func AddMintedGuest(dir, account string) error {
	r, err := Load(dir)
	if err != nil {
		return err
	}
	for _, existing := range r.MintedGuests {
		if existing == account {
			return nil
		}
	}
	if len(r.MintedGuests) >= MaxRoomGuests {
		return fmt.Errorf("room guest limit (%d) reached", MaxRoomGuests)
	}
	r.MintedGuests = append(r.MintedGuests, account)
	return write(dir, r)
}

// GuestCapacityAvailable reports whether another agent account may be minted.
func GuestCapacityAvailable(dir string) bool {
	r, err := Load(dir)
	return err == nil && len(r.MintedGuests) < MaxRoomGuests
}

// AllowedAccount reports whether account is explicitly provisioned for this
// room, including its dedicated owner login.
func AllowedAccount(dir, account string) bool {
	r, err := Load(dir)
	if err != nil {
		return false
	}
	if account == "owner" {
		return r.OwnerEnabled
	}
	for _, name := range r.IRCUsers {
		if name == account {
			return true
		}
	}
	for _, name := range r.MintedGuests {
		if name == account {
			return true
		}
	}
	return false
}

// SavePID updates only the agent pid.
func SavePID(dir string, pid int) error {
	r, err := Load(dir)
	if err != nil {
		return err
	}
	r.AgentPID = pid
	return write(dir, r)
}

// Dir returns the default room directory: <user config>/jkp.
func Dir() (string, error) {
	if dir := os.Getenv("JKP_ROOM_DIR"); dir != "" {
		return dir, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "jkp"), nil
}

func write(dir string, r Room) error {
	path := filepath.Join(dir, "room.json")
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}
