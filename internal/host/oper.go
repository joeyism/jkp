package host

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// EnsureOperSecret returns the persistent Ergo operator secret, creating it
// with owner-only permissions on first use.
func EnsureOperSecret(roomDir string) (string, error) {
	if err := os.MkdirAll(roomDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(roomDir, "ergo-oper.key")
	data, err := os.ReadFile(path)
	if err == nil {
		if len(data) == 0 {
			return "", fmt.Errorf("Ergo operator secret is empty")
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return "", err
		}
		return string(data), nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	var secret [32]byte
	if _, err := io.ReadFull(rand.Reader, secret[:]); err != nil {
		return "", err
	}
	value := base64.RawURLEncoding.EncodeToString(secret[:])
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if os.IsExist(err) {
		return EnsureOperSecret(roomDir)
	}
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(f, value); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return value, nil
}
