package sshkey

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestEphemeralHalvesMatch(t *testing.T) {
	p, err := Ephemeral("warren-test")
	if err != nil {
		t.Fatal(err)
	}
	pub, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(p.AuthorizedKey))
	if err != nil {
		t.Fatalf("public half does not parse: %v", err)
	}
	if comment != "warren-test" || pub.Type() != ssh.KeyAlgoED25519 {
		t.Errorf("got type %s comment %q", pub.Type(), comment)
	}
	signer, err := ssh.ParsePrivateKey(p.PrivatePEM)
	if err != nil {
		t.Fatalf("private half does not parse: %v", err)
	}
	if string(signer.PublicKey().Marshal()) != string(pub.Marshal()) {
		t.Error("private and public halves are different keys")
	}
}

func TestEphemeralIsFreshEachTime(t *testing.T) {
	a, _ := Ephemeral("")
	b, _ := Ephemeral("")
	if a.AuthorizedKey == b.AuthorizedKey {
		t.Error("two calls returned the same key")
	}
}

func TestWritePrivateIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	if err := WritePrivate(path, []byte("pem")); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivate(path, []byte("pem2")); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "pem2" {
		t.Errorf("content %q", data)
	}
	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(path)
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v, ssh refuses keys others can read", fi.Mode().Perm())
		}
	}
}

func TestReadPublicAcceptsThePrivateKeyPath(t *testing.T) {
	dir := t.TempDir()
	p, _ := Ephemeral("me@host")
	priv := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(priv+".pub", []byte(p.AuthorizedKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{priv, priv + ".pub"} {
		got, err := ReadPublic(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if got != p.AuthorizedKey {
			t.Errorf("%s: got %q", path, got)
		}
	}
}

func TestReadPublicRejectsNonKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.pub")
	_ = os.WriteFile(path, []byte("not a key"), 0o600)
	if _, err := ReadPublic(path); err == nil || !strings.Contains(err.Error(), "not an SSH public key") {
		t.Errorf("err = %v", err)
	}
}

func TestReadPublicFallsBackToThePrivateKeyWithoutAPub(t *testing.T) {
	p, _ := Ephemeral("")
	path := filepath.Join(t.TempDir(), "work_key")
	if err := os.WriteFile(path, p.PrivatePEM, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadPublic(path)
	if err != nil {
		t.Fatalf("private key with no .pub: %v", err)
	}
	want, _ := PublicFromPrivate(path)
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

// The TUI deletes its key directory when ssh exits; a proxy still writing must not recreate it.
func TestWritePrivateNeverRecreatesADeletedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	if err := WritePrivate(filepath.Join(dir, "id"), []byte("pem")); err == nil {
		t.Error("wrote a private key into a directory that no longer existed")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("recreated the deleted directory")
	}
}
