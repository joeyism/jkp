package host

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureOperSecretPersistsPrivateRandomSecret(t *testing.T) {
	dir := t.TempDir()
	first, err := EnsureOperSecret(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := EnsureOperSecret(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first == "" || first != second {
		t.Fatalf("secret changed or was empty: %q %q", first, second)
	}
	info, err := os.Stat(filepath.Join(dir, "ergo-oper.key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret mode = %o, want 600", info.Mode().Perm())
	}
}
