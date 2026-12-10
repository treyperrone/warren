package sshkey

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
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

// ownedSuffix marks a key file as warren's. Only a file with this marker beside it is ever
// reused, replaced or deleted: --identity-out pointed at someone's real key must not cost them it.
const ownedSuffix = ".warren"

// releaseGrace is how long the last connection waits before deleting the key, in case another
// connection's ssh has just started and read it but its proxy has not registered yet.
var releaseGrace = 3 * time.Second

// The lock is only ever held for local file work (never across a network call), so a healthy
// holder is done in milliseconds. lockWait outlasts lockStale so a waiter behind a lock left by a
// killed process takes it over instead of giving up first.
const (
	lockStale = 10 * time.Second
	lockWait  = 15 * time.Second
)

// Conn is one connection's hold on a favorite's shared key file.
//
// Every connection to one favorite uses the same file, because ssh's IdentityFile is fixed per
// Host. Two facts about ssh shape the rules:
//
//   - If the file does not exist when ssh starts, ssh reads it at login, which is after the
//     proxy has written it (checked against OpenSSH 10.0).
//   - If it DOES exist, ssh reads its public half at startup, before the proxy runs. Replacing
//     the key after that point makes ssh offer one key and sign with another.
//
// So the key is never replaced while it exists: a connection reuses whatever key is there and
// pushes it again (Instance Connect accepts a key for 60 s from each push). Each connection
// registers itself (Join) as early as possible, and the last one to close deletes the file, so
// between sessions nothing is on disk and the next connection starts from a fresh key. A lock
// serialises all of this.
type Conn struct {
	path, users, me string
	once            sync.Once
}

// Join registers a connection. Call it first thing, before any slow work: the key must not be
// deleted between ssh starting (and perhaps preloading it) and this connection taking hold.
func Join(path string) (*Conn, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// pid first, so a registration left by a killed process can be recognised as dead; a random
	// suffix, so two connections in one process (tests, or a future in-process caller) differ.
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	c := &Conn{path: path, users: path + ".users"}
	c.me = filepath.Join(c.users, strconv.Itoa(os.Getpid())+"-"+hex.EncodeToString(suffix))
	err := withLock(path+".lock", func() error {
		if err := os.MkdirAll(c.users, 0o700); err != nil {
			return err
		}
		// Sweep registrations of killed proxies (SIGKILL, or Windows ending the ProxyCommand
		// without a chance to clean up), so a reused pid cannot keep them alive for long. The
		// key itself is kept: ssh may already have read it, so it is reused, and deleted when
		// this connection, the new last one, closes.
		sweepDead(c.users)
		return os.WriteFile(c.me, nil, 0o600)
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Push uses the key in the file, creating one only if there is none, and pushes its public half.
//
// The lock covers choosing the key, not the push: SendSSHPublicKey is a network call with
// retries, and other connections must not time out behind it. Join already keeps the file from
// being deleted or replaced while this connection is registered.
func (c *Conn) Push(push func(pub string) error) error {
	var pub string
	err := withLock(c.path+".lock", func() error {
		var err error
		if _, serr := os.Stat(c.path); serr == nil {
			if _, oerr := os.Stat(c.path + ownedSuffix); oerr != nil {
				return fmt.Errorf("refusing to use %s: it exists and is not a key warren made", c.path)
			}
		}
		pub, err = PublicFromPrivate(c.path)
		if err != nil {
			// Absent (the normal case: no other connection open) or unreadable. A file warren
			// cannot parse is no use to anyone; replace it.
			pair, err := Ephemeral("warren-ephemeral")
			if err != nil {
				return err
			}
			if err := os.WriteFile(c.path+ownedSuffix, nil, 0o600); err != nil {
				return err
			}
			if err := WritePrivate(c.path, pair.PrivatePEM); err != nil {
				return err
			}
			if pub, err = PublicFromPrivate(c.path); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return push(pub)
}

// Release deregisters the connection; the last one out deletes the key. Safe to call more than
// once and from several goroutines (a signal handler and a deferred call): a second caller waits
// until the first has finished, so neither returns, and lets the process exit, mid-cleanup.
func (c *Conn) Release() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		last := false
		_ = withLock(c.path+".lock", func() error {
			_ = os.Remove(c.me)
			last = sweepDead(c.users) == 0
			return nil
		})
		if !last {
			return
		}
		// Last one out. Wait briefly, outside the lock, then delete only if nobody joined.
		time.Sleep(releaseGrace)
		_ = withLock(c.path+".lock", func() error { return leave(c.path, c.users, c.me) })
	})
}

// Shared is Join then Push, for callers with nothing slow in between.
func Shared(path string, push func(pub string) error) (release func(), err error) {
	c, err := Join(path)
	if err != nil {
		return nil, err
	}
	if err := c.Push(push); err != nil {
		c.Release()
		return nil, err
	}
	return c.Release, nil
}

// leave deregisters this connection and deletes the key once no live connection holds it.
// Registrations left by a process that was killed outright are swept here, by pid.
func leave(path, users, me string) error {
	_ = os.Remove(me)
	if sweepDead(users) > 0 {
		return nil // someone is still connected with this key
	}
	if _, err := os.Stat(path + ownedSuffix); err == nil {
		_ = os.Remove(path)
		_ = os.Remove(path + ownedSuffix)
	}
	_ = os.Remove(users)
	return nil
}

// sweepDead removes registrations whose process is gone and returns how many live ones remain.
func sweepDead(users string) int {
	entries, _ := os.ReadDir(users)
	live := 0
	for _, e := range entries {
		pidPart, _, _ := strings.Cut(e.Name(), "-")
		pid, err := strconv.Atoi(pidPart)
		if err != nil || !processAlive(pid) {
			_ = os.Remove(filepath.Join(users, e.Name()))
			continue
		}
		live++
	}
	return live
}

// withLock runs fn holding an exclusive lock file. A lock older than lockStale was left by a
// process that died holding it; it is taken over by renaming it away first, which only one
// waiter can win, and the lock is only ever removed by the holder whose token it contains.
func withLock(path string, fn func() error) error {
	tokenBytes := make([]byte, 8)
	_, _ = rand.Read(tokenBytes)
	token := hex.EncodeToString(tokenBytes)

	deadline := time.Now().Add(lockWait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, werr := f.WriteString(token)
			cerr := f.Close()
			if werr != nil || cerr != nil {
				_ = os.Remove(path)
				return errors.Join(werr, cerr)
			}
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		if fi, serr := os.Stat(path); serr == nil && time.Since(fi.ModTime()) > lockStale {
			stale := path + ".stale-" + token
			if os.Rename(path, stale) == nil {
				_ = os.Remove(stale)
			}
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("another warren ssh-proxy holds %s", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer func() {
		if b, err := os.ReadFile(path); err == nil && string(b) == token {
			_ = os.Remove(path)
		}
	}()
	return fn()
}
