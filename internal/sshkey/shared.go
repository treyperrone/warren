package sshkey

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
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
// connection's ssh has just started and read it but its proxy has not registered yet. That gap
// is a process start, milliseconds; a second covers it with room while keeping the wait short
// for anything that reads ssh's stderr to the end (the proxy holds it open until it exits).
var releaseGrace = 1 * time.Second

// The lock is only ever held for local file work (never across a network call), so a holder is
// done in milliseconds; lockWait is generous only to ride out a slow disk.
const lockWait = 15 * time.Second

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
	grace           time.Duration
	stopBeat        chan struct{}
	beatDone        chan struct{}
}

// Registrations are refreshed every heartbeat; one not refreshed for staleAfter is dead even
// if its pid now belongs to some unrelated process, which a pid check alone cannot tell.
var (
	heartbeat  = time.Minute
	staleAfter = 10 * time.Minute
)

// Private marks the key path as this connection's alone (the TUI's per-connection temporary
// directory): nobody else can be reading it, so Release deletes it at once instead of waiting
// out the grace, which would only hold ssh's stderr open and stall the caller's screen.
func (c *Conn) Private() { c.grace = 0 }

// Join registers a connection. Call it first thing, before any slow work: the key must not be
// deleted between ssh starting (and perhaps preloading it) and this connection taking hold.
func Join(path string) (*Conn, error) { return join(path, true) }

// JoinExisting is Join for a key in a directory someone else owns and deletes (the TUI's
// per-connection temp directory): if it is gone, the connection is over, and recreating it
// would leave a key nobody cleans up.
func JoinExisting(path string) (*Conn, error) { return join(path, false) }

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// foreignKey reports whether path is a key without warren's marker. It is asked without the lock,
// so another connection may be deleting the key and then its marker (or creating the marker and
// then the key) between the two looks. Someone's own key gives the same answer every time.
func foreignKey(path string, exists func(string) bool) bool {
	for i := 0; i < 3; i++ {
		if !exists(path) || exists(path+ownedSuffix) {
			return false
		}
	}
	return true
}

func join(path string, mkdir bool) (*Conn, error) {
	// Before creating the lock and registrations beside it: a path holding someone's own key
	// is refused without leaving files next to it. (Push checks again under the lock.)
	if foreignKey(path, fileExists) {
		return nil, fmt.Errorf("refusing to use %s: it exists and is not a key warren made", path)
	}
	if mkdir {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	} else if _, err := os.Stat(filepath.Dir(path)); err != nil {
		return nil, err
	}
	// pid first, so a registration left by a killed process can be recognised as dead; a random
	// suffix, so two connections in one process (tests, or a future in-process caller) differ.
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	c := &Conn{path: path, users: path + ".users", grace: releaseGrace}
	if runtime.GOOS == "windows" {
		// Windows OpenSSH ends the ProxyCommand without a signal it can handle, so a grace
		// spent waiting is likely to be cut short with the key still on disk. Deleting as soon
		// as the session ends is the better trade there.
		c.grace = 0
	}
	c.me = filepath.Join(c.users, strconv.Itoa(os.Getpid())+"-"+hex.EncodeToString(suffix)+"-"+hostID)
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
	c.stopBeat, c.beatDone = make(chan struct{}), make(chan struct{})
	every := heartbeat // read here, not in the goroutine
	go func() {
		defer close(c.beatDone)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				// Rewritten, not just touched: after a long sleep another connection may have
				// swept this registration as stale, and a touch on a missing file does nothing.
				// And the time set explicitly: truncating an empty file need not move its mtime.
				now := time.Now()
				_ = os.WriteFile(c.me, nil, 0o600)
				_ = os.Chtimes(c.me, now, now)
			case <-c.stopBeat:
				return
			}
		}
	}()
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
			_, serr := os.Stat(c.path)
			exists := !errors.Is(serr, os.ErrNotExist)
			// An existing key is replaced only when nobody else can be using it: another live
			// connection's ssh may have read its public half, and a transient read error here
			// (a Windows sharing violation, a scanner) must not swap the key under it.
			if exists && sweepDead(c.users) > 1 {
				return fmt.Errorf("reading %s, which another connection is using: %w", c.path, err)
			}
			pair, err := Ephemeral("warren-ephemeral")
			if err != nil {
				return err
			}
			if err := os.WriteFile(c.path+ownedSuffix, nil, 0o600); err != nil {
				return err
			}
			if err := WritePrivate(c.path, pair.PrivatePEM); err != nil {
				// No key, so no claim: a file someone puts here later is theirs. But an old key
				// that couldn't be replaced is still warren's and keeps its marker.
				if _, serr := os.Stat(c.path); errors.Is(serr, os.ErrNotExist) {
					_ = os.Remove(c.path + ownedSuffix)
				}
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

// Known limit: ssh reads an existing key at startup, and its proxy registers a few milliseconds
// later. If the last other connection finishes its grace and deletes the key inside those
// milliseconds, this connection makes a new key and its login fails once; a retry connects.
// Closing that fully would mean keeping private keys on disk between sessions.
//
// Release deregisters the connection; the last one out deletes the key. Safe to call more than
// once and from several goroutines (a signal handler and a deferred call): a second caller waits
// until the first has finished, so neither returns, and lets the process exit, mid-cleanup.
func (c *Conn) Release() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		close(c.stopBeat)
		<-c.beatDone // a tick in flight must not rewrite the registration after it is removed
		last := false
		_ = withLock(c.path+".lock", func() error {
			_ = os.Remove(c.me)
			last = sweepDead(c.users) == 0
			return nil
		})
		if !last {
			return
		}
		// Nothing of warren's to delete (this connection failed before any key was made): no
		// grace to wait. Otherwise every last connection, pushed or not, waits it out, so a key
		// another ssh has just read is never deleted early and none outlives its sessions.
		if _, err := os.Stat(c.path + ownedSuffix); err != nil {
			_ = withLock(c.path+".lock", func() error { return leave(c.path, c.users, c.me) })
			return
		}
		// Last one out. Wait briefly, outside the lock, then delete only if nobody joined.
		time.Sleep(c.grace)
		_ = withLock(c.path+".lock", func() error { return leave(c.path, c.users, c.me) })
	})
}

// leave deregisters this connection and deletes the key once no live connection holds it.
// Registrations left by a process that was killed outright are swept here, by pid.
func leave(path, users, me string) error {
	_ = os.Remove(me)
	if sweepDead(users) > 0 {
		return nil // someone is still connected with this key
	}
	if _, err := os.Stat(path + ownedSuffix); err == nil {
		// The marker goes only with the key: a key that couldn't be deleted (Windows, held open
		// by ssh.exe or a scanner) keeps its claim, so the next connection reuses it instead of
		// refusing a file it can no longer tell is warren's.
		if err := os.Remove(path); err == nil || errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(path + ownedSuffix)
		}
	}
	_ = os.Remove(users)
	return nil
}

// hostID names the machine and, on Linux, the pid namespace a registration's pid belongs to. A
// home directory can be shared (NFS, a container that mounts ~/.ssh), and a live connection on
// the other side would otherwise look like a dead process here and lose its key.
var hostID = func() string {
	name, _ := os.Hostname()
	ns, _ := os.Readlink("/proc/self/ns/pid")
	sum := sha256.Sum256([]byte(name + "\x00" + ns))
	return hex.EncodeToString(sum[:4])
}()

// sweepDead removes registrations whose process is gone and returns how many live ones remain.
func sweepDead(users string) int {
	entries, _ := os.ReadDir(users)
	live := 0
	for _, e := range entries {
		parts := strings.SplitN(e.Name(), "-", 3) // pid, random, host
		pid, err := strconv.Atoi(parts[0])
		// A pid means nothing on another machine: only the heartbeat speaks for that one.
		elsewhere := len(parts) == 3 && parts[2] != hostID
		info, ierr := e.Info()
		stale := ierr != nil || time.Since(info.ModTime()) > staleAfter
		if err != nil || stale || (!elsewhere && !processAlive(pid)) {
			_ = os.Remove(filepath.Join(users, e.Name()))
			continue
		}
		live++
	}
	return live
}

// WithLock runs fn holding the same lock a key file at keyPath uses, for other per-favorite
// state that has to change atomically with respect to concurrent connections.
func WithLock(keyPath string, fn func() error) error { return withLock(keyPath+".lock", fn) }

// withLock runs fn holding an exclusive OS lock on path (flock / LockFileEx). The lock file is
// never deleted: removing it while another process waits on the old inode is exactly the race a
// file lock exists to avoid. It is an empty file and costs nothing to leave.
func withLock(path string, fn func() error) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	deadline := time.Now().Add(lockWait)
	for {
		ok, err := tryLock(f)
		if err != nil {
			return err
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("another warren ssh-proxy holds %s", path)
		}
		time.Sleep(25 * time.Millisecond)
	}
	defer unlock(f)
	return fn()
}

// SSHConfigPath prepares a path for an ssh option or ProxyCommand. ssh expands % tokens in both,
// so % is doubled; and on Unix it runs a ProxyCommand through a shell, where warren wraps paths
// in double quotes, so a path holding a double quote, $ or backtick is refused rather than
// expanded into something else.
func SSHConfigPath(p string) (string, error) { return SSHConfigPathFor(p, runtime.GOOS) }

// SSHConfigPathFor is SSHConfigPath for the ssh of another OS (ssh-config's block, in tests).
func SSHConfigPathFor(p, goos string) (string, error) {
	bad := "\"$`\n"
	if goos == "windows" {
		// OpenSSH's tokenizer unescapes a backslash inside double quotes on Windows too, which
		// turns a UNC \\server\share into \server\share. Windows OpenSSH and warren both take
		// forward slashes, so use those.
		p = strings.ReplaceAll(p, `\`, "/")
	} else {
		bad += `\` // sh and ssh's own tokenizer both unescape it inside double quotes
	}
	if strings.ContainsAny(p, bad) {
		return "", fmt.Errorf("can't use %q in an ssh command line: it contains a quote, $, backtick, backslash or newline", p)
	}
	return strings.ReplaceAll(p, "%", "%%"), nil
}
