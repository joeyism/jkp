package ergoacct

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestExistingErgoAccountGetsPasswordUpdated(t *testing.T) {
	updated := false
	err := ensureAccount("host", func() error {
		return errAccountExists
	}, func() error {
		updated = true
		return nil
	}, func() error { t.Fatal("reclaim"); return nil })
	if err != nil || !updated {
		t.Fatalf("ensureAccount err=%v updated=%v", err, updated)
	}
}

func TestRegistrarRejectsMissingOperatorPassword(t *testing.T) {
	if err := (Registrar{}).Register("user", "pw"); err == nil || !strings.Contains(err.Error(), "operator password is required") {
		t.Fatalf("missing password error=%v", err)
	}
}

func TestRegistrarCanAuthenticateWithSASL(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	seen := make(chan string, 16)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			seen <- line
			switch {
			case line == "CAP LS 302":
				fmt.Fprint(conn, ":srv CAP * LS :sasl\r\n")
			case line == "CAP REQ :sasl":
				fmt.Fprint(conn, ":srv CAP * ACK :sasl\r\n")
			case line == "AUTHENTICATE PLAIN":
				fmt.Fprint(conn, "AUTHENTICATE +\r\n")
			case strings.HasPrefix(line, "AUTHENTICATE "):
				fmt.Fprint(conn, ":srv 903 setup :SASL success\r\n")
			case strings.HasPrefix(line, "USER "):
				fmt.Fprint(conn, ":srv 001 setup :welcome\r\n")
			case strings.HasPrefix(line, "OPER "):
				fmt.Fprint(conn, ":srv 381 setup :opered\r\n")
			case strings.HasPrefix(line, "NICKSERV SAREGISTER "):
				fmt.Fprint(conn, ":srv NOTICE setup :Successfully registered account test\r\n")
			case strings.HasPrefix(line, "QUIT "):
				return
			}
		}
	}()
	r := Registrar{Addr: ln.Addr().String(), OperUser: "admin", OperPass: "secret", UseSASL: true}
	if err := r.Register("test", "pw"); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(time.Second)
	var got []string
	for len(got) < 9 {
		select {
		case line := <-seen:
			got = append(got, line)
		case <-deadline:
			goto done
		}
	}
done:
	wantAuth := "AUTHENTICATE " + base64.StdEncoding.EncodeToString([]byte("\x00admin\x00secret"))
	if !strings.Contains(strings.Join(got, "\n"), wantAuth) {
		t.Fatalf("SASL credential not sent: %v", got)
	}
}

func TestRegistrarSASLMultilineCapabilities(t *testing.T) {
	for _, capabilities := range []struct {
		name, first, last             string
		uncolonizedLS, uncolonizedACK bool
	}{
		{name: "sasl on final line", first: "account-notify", last: "sasl=PLAIN"},
		{name: "sasl on continuation", first: "sasl=PLAIN", last: "account-notify"},
		{name: "uncolonized ACK", last: "sasl", uncolonizedACK: true},
		{name: "uncolonized LS and ACK", last: "sasl", uncolonizedLS: true, uncolonizedACK: true},
	} {
		t.Run(capabilities.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(3 * time.Second))
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimSpace(line)
					switch {
					case line == "CAP LS 302":
						if capabilities.first != "" {
							fmt.Fprintf(conn, ":srv CAP * LS * :%s\r\n", capabilities.first)
							// Separate TCP writes reproduce Ergo's continuation
							// arriving before the final capability list.
							time.Sleep(30 * time.Millisecond)
						}
						colon := ":"
						if capabilities.uncolonizedLS {
							colon = ""
						}
						fmt.Fprintf(conn, ":ergo.test CAP * LS %s%s\r\n", colon, capabilities.last)
					case line == "CAP REQ :sasl":
						colon := ":"
						if capabilities.uncolonizedACK {
							colon = ""
						}
						fmt.Fprintf(conn, ":srv CAP * NEW :account-notify\r\n:ergo.test CAP * ACK %ssasl\r\n", colon)
					case line == "AUTHENTICATE PLAIN":
						fmt.Fprint(conn, "AUTHENTICATE +\r\n")
					case strings.HasPrefix(line, "AUTHENTICATE "):
						// Coalesce the next stage's response in the same
						// write to check that buffered lines survive.
						fmt.Fprint(conn, ":srv 903 setup :SASL success\r\n:srv 001 setup :welcome\r\n")
					case strings.HasPrefix(line, "OPER "):
						fmt.Fprint(conn, ":srv 381 setup :opered\r\n")
					case line == "NICKSERV SAREGISTER test pw":
						fmt.Fprint(conn, ":srv NOTICE setup :Successfully registered account test\r\n")
					case strings.HasPrefix(line, "QUIT "):
						return
					}
				}
			}()
			r := Registrar{Addr: ln.Addr().String(), OperUser: "admin", OperPass: "secret", UseSASL: true}
			err = r.Register("test", "pw")
			<-done
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNewErgoAccountDoesNotNeedPasswordUpdate(t *testing.T) {
	updated := false
	err := ensureAccount("guest", func() error { return nil }, func() error {
		updated = true
		return nil
	}, func() error { t.Fatal("reclaim"); return nil })
	if err != nil || updated {
		t.Fatalf("ensureAccount err=%v updated=%v", err, updated)
	}
}

func TestAccountUpdateFailureIsReturned(t *testing.T) {
	want := errors.New("passwd failed")
	err := ensureAccount("guest", func() error { return errAccountExists }, func() error { return want }, func() error { t.Fatal("reclaim"); return nil })
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want wrapped %v", err, want)
	}
}

func TestReservedErgoAccountIsReclaimedThenRegistered(t *testing.T) {
	var steps []string
	err := ensureAccount("host",
		func() error {
			steps = append(steps, "register")
			if len(steps) == 1 {
				return errAccountReserved
			}
			return nil
		},
		func() error {
			steps = append(steps, "passwd")
			return nil
		},
		func() error {
			steps = append(steps, "reclaim")
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(steps, ",") != "register,reclaim,register" {
		t.Fatalf("steps = %v", steps)
	}
}

func TestEraseConfirmCodeParsesNickServNotice(t *testing.T) {
	got := eraseConfirmCode("To confirm, run this command: /NS ERASE host abc123def", "host")
	if got != "abc123def" {
		t.Fatalf("code = %q", got)
	}
}
