package sshkey

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// osUser is a conservative POSIX login name. The user ends up in an ssh ProxyCommand, which ssh
// runs through a shell, and it can come from an instance tag: anyone able to tag an instance must
// not be able to put shell syntax on the operator's machine.
var osUser = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,31}$`)

// ValidUser reports whether u is safe and plausible as an OS user name.
func ValidUser(u string) bool { return osUser.MatchString(u) }

// CheckUser returns an error naming where a bad user came from.
func CheckUser(u, source string) error {
	if ValidUser(u) {
		return nil
	}
	return fmt.Errorf("refusing OS user %q from %s: not a valid login name (letters, digits, _ . -)", u, source)
}

// PublicFromPrivate reads a private key file and returns its public half in authorized_keys form.
func PublicFromPrivate(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), nil
}

// Timings for a key file shared by every connection to one favorite. Instance Connect honours a
// pushed key for 60 s; the windows below keep a reused key well inside that.
const (
	// ReuseWindow: a key younger than this is reused (and pushed again) by the next connection
	// instead of being replaced under a login that may still be reading it.
	ReuseWindow = 30 * time.Second
	// SafeDeleteAge: a connection that ends may delete the key once it is this old, by which
	// time anyone who reused it (within ReuseWindow) has long since logged in.
	SafeDeleteAge = 45 * time.Second
	// Expiry: the key cannot authenticate anything after this, so it is removed regardless.
	Expiry = 65 * time.Second

	lockWait  = 10 * time.Second
	lockStale = 15 * time.Second
)

// now is time.Now, replaceable in tests that need a key to be old without waiting for it.
var now = time.Now

// Shared provides the ephemeral key at path for one connection and pushes its public half.
//
// Several connections to one favorite share the file, because ssh's IdentityFile is fixed per
// Host and has no per-connection token. Without coordination they overwrite and delete each
// other's key mid-login (VS Code opens several at once). So: a lock serialises "choose a key and
// push it"; a fresh key is reused rather than replaced; and a connection only ever deletes the
// file if it still holds the key it saw, and only once nobody can still be logging in with it.
//
// release is safe to call more than once. Leftover files are harmless: the key was never in any
// authorized_keys, and Instance Connect stopped honouring it after 60 s.
func Shared(path string, push func(pub string) error) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	unlock, err := lock(path + ".lock")
	if err != nil {
		return nil, err
	}
	defer unlock()

	var pub string
	if fi, err := os.Stat(path); err == nil && now().Sub(fi.ModTime()) < ReuseWindow {
		pub, _ = PublicFromPrivate(path)
	}
	if pub == "" {
		pair, err := Ephemeral("warren-ephemeral")
		if err != nil {
			return nil, err
		}
		if err := WritePrivate(path, pair.PrivatePEM); err != nil {
			return nil, err
		}
		// Read back rather than using pair.AuthorizedKey, so a new key and a reused one are
		// pushed in the same form.
		if pub, err = PublicFromPrivate(path); err != nil {
			return nil, err
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	written := fi.ModTime()
	if err := push(pub); err != nil {
		return nil, err
	}

	removeIfOurs := func(minAge time.Duration) {
		fi, err := os.Stat(path)
		if err != nil || !fi.ModTime().Equal(written) || now().Sub(written) < minAge {
			return
		}
		_ = os.Remove(path)
	}
	timer := time.AfterFunc(time.Until(written.Add(Expiry)), func() { removeIfOurs(0) })
	return func() {
		timer.Stop()
		removeIfOurs(SafeDeleteAge)
	}, nil
}

// lock takes an exclusive lock file, waiting for a holder to finish and breaking a lock left by
// a process that died holding it.
func lock(path string) (func(), error) {
	deadline := time.Now().Add(lockWait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(path) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if fi, serr := os.Stat(path); serr == nil && time.Since(fi.ModTime()) > lockStale {
			_ = os.Remove(path)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("another warren ssh-proxy holds %s", path)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
