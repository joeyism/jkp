// Package ergoacct creates and updates SASL accounts on an Ergo server using
// an operator connection.
package ergoacct

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

var (
	errAccountExists   = errors.New("Ergo account already exists")
	errAccountReserved = errors.New("Ergo account name reserved")
)

// Registrar performs NickServ account operations over an IRC operator
// connection.
type Registrar struct {
	Addr     string
	OperUser string
	OperPass string
	UseSASL  bool
	SASLUser string
	SASLPass string
}

// Register creates an account, updates the password of an existing account,
// or reclaims a reserved name before creating it.
func (r Registrar) Register(nick, pass string) error {
	return r.withOperator(func(send func(string), readUntilAny func(...string) string) error {
		return ensureAccount(nick, func() error {
			send(fmt.Sprintf("NICKSERV SAREGISTER %s %s", nick, pass))
			response := readUntilAny("Successfully registered account "+nick, "Account already exists", "Name reserved due to a prior registration")
			if strings.Contains(response, "Successfully registered account "+nick) {
				return nil
			}
			if strings.Contains(response, "Account already exists") {
				return errAccountExists
			}
			if strings.Contains(response, "Name reserved due to a prior registration") {
				return errAccountReserved
			}
			return fmt.Errorf("SAREGISTER %s failed: %s", nick, strings.TrimSpace(response))
		}, func() error {
			send(fmt.Sprintf("NICKSERV PASSWD %s %s", nick, pass))
			response := readUntilAny("Password changed")
			if !strings.Contains(response, "Password changed") {
				return fmt.Errorf("PASSWD %s failed: %s", nick, strings.TrimSpace(response))
			}
			return nil
		}, func() error {
			send(fmt.Sprintf("NICKSERV ERASE %s", nick))
			response := readUntilAny("To confirm", "Successfully unregistered account "+nick)
			if !strings.Contains(response, "Successfully unregistered account "+nick) {
				code := eraseConfirmCode(response, nick)
				if code == "" {
					return fmt.Errorf("ERASE %s failed: %s", nick, strings.TrimSpace(response))
				}
				send(fmt.Sprintf("NICKSERV ERASE %s %s", nick, code))
				response = readUntilAny("Successfully unregistered account " + nick)
				if !strings.Contains(response, "Successfully unregistered account "+nick) {
					return fmt.Errorf("ERASE %s confirm failed: %s", nick, strings.TrimSpace(response))
				}
			}
			return nil
		})
	})
}

// RegisterNew only creates a fresh account. It never changes or erases an
// account that already exists; callers can safely retry with a new random nick.
func (r Registrar) RegisterNew(nick, pass string) error {
	return r.withOperator(func(send func(string), readUntilAny func(...string) string) error {
		send(fmt.Sprintf("NICKSERV SAREGISTER %s %s", nick, pass))
		response := readUntilAny("Successfully registered account "+nick, "Account already exists", "Name reserved due to a prior registration")
		switch {
		case strings.Contains(response, "Successfully registered account "+nick):
			return nil
		case strings.Contains(response, "Account already exists"):
			return errAccountExists
		case strings.Contains(response, "Name reserved due to a prior registration"):
			return errAccountReserved
		default:
			return fmt.Errorf("SAREGISTER %s failed: %s", nick, strings.TrimSpace(response))
		}
	})
}

// Erase permanently unregisters a NickServ account through the operator
// connection. Ergo may require a one-time confirmation code.
func (r Registrar) Erase(nick string) error {
	return r.withOperator(func(send func(string), readUntilAny func(...string) string) error {
		send(fmt.Sprintf("KILL %s :jkp account revoked", nick))
		send(fmt.Sprintf("NICKSERV ERASE %s", nick))
		response := readUntilAny("To confirm", "Successfully unregistered account "+nick)
		if strings.Contains(response, "Successfully unregistered account "+nick) {
			return nil
		}
		code := eraseConfirmCode(response, nick)
		if code == "" {
			return fmt.Errorf("ERASE %s failed: %s", nick, strings.TrimSpace(response))
		}
		send(fmt.Sprintf("NICKSERV ERASE %s %s", nick, code))
		response = readUntilAny("Successfully unregistered account " + nick)
		if !strings.Contains(response, "Successfully unregistered account "+nick) {
			return fmt.Errorf("ERASE %s confirm failed: %s", nick, strings.TrimSpace(response))
		}
		return nil
	})
}

// Kill disconnects all active sessions using nick if one is present.
func (r Registrar) Kill(nick string) error {
	if nick == "" || strings.ContainsAny(nick, " \r\n,") {
		return fmt.Errorf("invalid IRC account name")
	}
	return r.withOperator(func(send func(string), _ func(...string) string) error {
		send(fmt.Sprintf("KILL %s :jkp credentials rotated or revoked", nick))
		return nil
	})
}

func (r Registrar) withOperator(operation func(send func(string), readUntilAny func(...string) string) error) error {
	addr := r.Addr
	if addr == "" {
		addr = "127.0.0.1:6667"
	}
	operUser, operPass := r.OperUser, r.OperPass
	if operUser == "" {
		operUser = "admin"
	}
	if operPass == "" {
		return fmt.Errorf("Ergo operator password is required")
	}
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	send := func(line string) { _, _ = fmt.Fprintf(conn, "%s\r\n", line) }
	reader := bufio.NewReader(conn)
	readUntil := func(accept func(string) bool) string {
		var all strings.Builder
		conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		for {
			line, err := reader.ReadString('\n')
			all.WriteString(line)
			if err != nil {
				break
			}
			if accept(line) {
				return all.String()
			}
		}
		return all.String()
	}
	readUntilAny := func(markers ...string) string {
		return readUntil(func(line string) bool {
			for _, marker := range markers {
				if strings.Contains(line, marker) {
					return true
				}
			}
			return false
		})
	}
	capCommand := func(line string) (string, bool, []string) {
		fields := strings.Fields(line)
		if len(fields) > 0 && strings.HasPrefix(fields[0], "@") {
			fields = fields[1:]
		}
		if len(fields) > 0 && strings.HasPrefix(fields[0], ":") {
			fields = fields[1:]
		}
		if len(fields) < 4 || fields[0] != "CAP" {
			return "", false, nil
		}
		subcommand := fields[2]
		continuation := fields[3] == "*"
		capabilities := fields[3:]
		if continuation {
			capabilities = fields[4:]
		}
		if len(capabilities) > 0 {
			capabilities[0] = strings.TrimPrefix(capabilities[0], ":")
		}
		return subcommand, continuation, capabilities
	}
	if r.UseSASL {
		send("CAP LS 302")
		sasl, complete := false, false
		response := readUntil(func(line string) bool {
			command, continuation, capabilities := capCommand(line)
			if command != "LS" {
				return false
			}
			for _, capability := range capabilities {
				name, _, _ := strings.Cut(capability, "=")
				if name == "sasl" {
					sasl = true
				}
			}
			complete = !continuation
			return complete
		})
		if !complete || !sasl {
			return fmt.Errorf("Ergo does not advertise SASL: %s", strings.TrimSpace(response))
		}
		send("CAP REQ :sasl")
		acknowledged := false
		response = readUntil(func(line string) bool {
			command, _, _ := capCommand(line)
			acknowledged = command == "ACK"
			return acknowledged || command == "NAK"
		})
		if !acknowledged {
			return fmt.Errorf("Ergo SASL capability rejected: %s", strings.TrimSpace(response))
		}
		send("AUTHENTICATE PLAIN")
		if response := readUntilAny("AUTHENTICATE +"); !strings.Contains(response, "AUTHENTICATE +") {
			return fmt.Errorf("Ergo SASL challenge failed: %s", strings.TrimSpace(response))
		}
		saslUser := r.SASLUser
		if saslUser == "" {
			saslUser = operUser
		}
		saslPass := r.SASLPass
		if saslPass == "" {
			saslPass = operPass
		}
		credential := base64.StdEncoding.EncodeToString([]byte("\x00" + saslUser + "\x00" + saslPass))
		send("AUTHENTICATE " + credential)
		if response := readUntilAny(" 903 "); !strings.Contains(response, " 903 ") {
			return fmt.Errorf("Ergo SASL authentication failed: %s", strings.TrimSpace(response))
		}
		send("CAP END")
	}
	send("NICK jkpsetup")
	send("USER jkpsetup 0 * :jkp setup")
	if response := readUntilAny(" 001 "); !strings.Contains(response, " 001 ") {
		return fmt.Errorf("Ergo registration failed: %s", strings.TrimSpace(response))
	}
	send("OPER " + operUser + " " + operPass)
	if response := readUntilAny(" 381 ", " 464 ", " 491 "); !strings.Contains(response, " 381 ") {
		return fmt.Errorf("Ergo OPER failed: %s", strings.TrimSpace(response))
	}
	err = operation(send, readUntilAny)
	send("QUIT :done")
	return err
}

func ensureAccount(nick string, register, updatePassword, reclaim func() error) error {
	if err := register(); err == nil {
		return nil
	} else if errors.Is(err, errAccountExists) {
		if err := updatePassword(); err != nil {
			return fmt.Errorf("update password for existing Ergo account %s: %w", nick, err)
		}
		return nil
	} else if errors.Is(err, errAccountReserved) {
		if err := reclaim(); err != nil {
			return fmt.Errorf("reclaim reserved Ergo account %s: %w", nick, err)
		}
		if err := register(); err != nil {
			return fmt.Errorf("reregister Ergo account %s: %w", nick, err)
		}
		return nil
	} else {
		return err
	}
}

func eraseConfirmCode(response, nick string) string {
	marker := "/NS ERASE " + nick + " "
	idx := strings.LastIndex(response, marker)
	if idx < 0 {
		marker = "NICKSERV ERASE " + nick + " "
		idx = strings.LastIndex(response, marker)
	}
	if idx < 0 {
		return ""
	}
	fields := strings.Fields(strings.TrimSpace(response[idx+len(marker):]))
	if len(fields) == 0 {
		return ""
	}
	return strings.TrimRight(fields[0], ".")
}
