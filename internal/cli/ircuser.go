package cli

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/joey/jkp/internal/ergoacct"
	"github.com/joey/jkp/internal/room"
)

var ircUserNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,19}$`)

func (c *CLI) ircUser(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: usage: jkp irc-user owner | add <name> | list | remove <name|--owner>", ErrUsage)
	}
	if args[0] == "add" && (len(args) != 2 || !ircUserNameRE.MatchString(args[1])) {
		return fmt.Errorf("%w: usage: jkp irc-user add <name> (lowercase letters, digits, underscore, or hyphen; 1-20 characters)", ErrUsage)
	}
	if args[0] == "remove" && len(args) == 2 && args[1] != "--owner" && !ircUserNameRE.MatchString(args[1]) {
		return fmt.Errorf("%w: invalid IRC username", ErrUsage)
	}
	dir, err := c.RoomDir()
	if err != nil {
		return err
	}
	roomState, err := room.Load(dir)
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return fmt.Errorf("%w: usage: jkp irc-user list", ErrUsage)
		}
		if roomState.OwnerEnabled {
			fmt.Fprintln(c.out, "owner")
		}
		for _, user := range roomState.IRCUsers {
			fmt.Fprintln(c.out, user)
		}
		return nil
	case "owner":
		if len(args) != 1 {
			return fmt.Errorf("%w: usage: jkp irc-user owner", ErrUsage)
		}
		password, err := secureIRCPassword()
		if err != nil {
			return err
		}
		register, _, err := c.ircUserOps(dir)
		if err != nil {
			return err
		}
		if err := register("owner", password); err != nil {
			return err
		}
		if err := room.SetOwnerEnabled(dir, true); err != nil {
			return err
		}
		return c.printIRCSettings(roomState, "owner", password)
	case "add":
		if len(args) != 2 || !ircUserNameRE.MatchString(args[1]) {
			return fmt.Errorf("%w: usage: jkp irc-user add <name> (lowercase letters, digits, underscore, or hyphen; 1-20 characters)", ErrUsage)
		}
		account := "u_" + args[1]
		password, err := secureIRCPassword()
		if err != nil {
			return err
		}
		register, _, err := c.ircUserOps(dir)
		if err != nil {
			return err
		}
		if err := register(account, password); err != nil {
			return err
		}
		if err := room.AddIRCUser(dir, account); err != nil {
			return err
		}
		return c.printIRCSettings(roomState, account, password)
	case "remove":
		if len(args) != 2 {
			return fmt.Errorf("%w: usage: jkp irc-user remove <name|--owner>", ErrUsage)
		}
		account := ""
		if args[1] == "--owner" {
			if !roomState.OwnerEnabled {
				return fmt.Errorf("owner IRC account is not enabled")
			}
			account = "owner"
		} else {
			if !ircUserNameRE.MatchString(args[1]) {
				return fmt.Errorf("%w: invalid IRC username", ErrUsage)
			}
			account = "u_" + args[1]
		}
		_, erase, err := c.ircUserOps(dir)
		if err != nil {
			return err
		}
		if err := erase(account); err != nil {
			return err
		}
		if account == "owner" {
			return room.SetOwnerEnabled(dir, false)
		}
		return room.RemoveIRCUser(dir, account)
	default:
		return fmt.Errorf("%w: unknown irc-user action %q", ErrUsage, args[0])
	}
}

func (c *CLI) ircUserOps(dir string) (register func(string, string) error, erase func(string) error, err error) {
	if c.RegisterIRCUser != nil && c.EraseIRCUser != nil {
		return c.RegisterIRCUser, c.EraseIRCUser, nil
	}
	registrar, err := operatorRegistrar(dir, true)
	if err != nil {
		return nil, nil, err
	}
	register = func(nick, password string) error {
		if err := registrar.Register(nick, password); err != nil {
			return err
		}
		return registrar.Kill(nick)
	}
	erase = registrar.Erase
	return register, erase, nil
}

func operatorRegistrar(dir string, requireHardened bool) (ergoacct.Registrar, error) {
	hardened := false
	if _, err := os.Stat(filepath.Join(dir, "ergo-hardened")); err == nil {
		hardened = true
	}
	if requireHardened && !hardened {
		return ergoacct.Registrar{}, fmt.Errorf("Ergo is not hardened and running; start the room with jkp host first")
	}
	secret, err := os.ReadFile(filepath.Join(dir, "ergo-oper.key"))
	if err != nil {
		return ergoacct.Registrar{}, fmt.Errorf("read Ergo operator secret: %w", err)
	}
	return ergoacct.Registrar{Addr: "127.0.0.1:6667", OperUser: "admin", OperPass: strings.TrimSpace(string(secret)), SASLUser: "jkpsetup", UseSASL: hardened}, nil
}

func (c *CLI) printIRCSettings(state room.Room, account, password string) error {
	if state.PublicHost == "" || state.PublicPort == 0 {
		return fmt.Errorf("room has no saved host address; rerun jkp host")
	}
	fmt.Fprintf(c.out, "Server: %s\nPort: %d\nTLS: on\n", state.PublicHost, state.PublicPort)
	fmt.Fprintf(c.out, "Nickname: %s\n", account)
	if state.FP != "" {
		fmt.Fprintf(c.out, "Certificate SHA-256 pin: %s\n", state.FP)
	} else {
		fmt.Fprintln(c.out, "Certificate: verified by system trust store")
	}
	fmt.Fprintf(c.out, "SASL username: %s\nSASL password: %s\n", account, password)
	fmt.Fprintln(c.out, "Send a direct message to host to talk to the bound OpenCode session.")
	return nil
}

func secureIRCPassword() (string, error) {
	var secret [32]byte
	if _, err := io.ReadFull(rand.Reader, secret[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(secret[:]), nil
}
