// Package sshkey makes and reads the SSH keys warren pushes with EC2 Instance Connect.
//
// The default is an ephemeral ed25519 key per connection: Instance Connect only honours a pushed
// key for 60 seconds, so there is no reason for one to outlive the connection, and nothing
// long-lived has to exist in ~/.ssh for SSH over SSM to work. A long-lived key stays available
// (--key <path>) for people who want their usual identity.
package sshkey

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Pair is one generated key: the public half in authorized_keys form (what SendSSHPublicKey
// takes) and the private half as an OpenSSH PEM file (what ssh -i reads).
type Pair struct {
	AuthorizedKey string
	PrivatePEM    []byte
}

// Ephemeral generates a fresh ed25519 key. comment ends up in the public key's comment field,
// which is all the remote side ever sees of it.
func Ephemeral(comment string) (Pair, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Pair{}, err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return Pair{}, err
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return Pair{}, err
	}
	authorized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	if comment != "" {
		authorized += " " + comment
	}
	return Pair{AuthorizedKey: authorized, PrivatePEM: pem.EncodeToMemory(block)}, nil
}

// WritePrivate writes a private key where ssh will look for it: the file
// 0600 (ssh refuses a key others can read), and written to a temporary name first so ssh can
// never read a half-written file.
//
// The directory must exist (Join makes it). It is never recreated here: the TUI deletes its
// per-connection directory when ssh exits, and a proxy still mid-Push must not put a private key
// back into a directory nobody will delete again.
func WritePrivate(path string, pemBytes []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(pemBytes); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// os.Rename replaces an existing file on every OS (MoveFileEx with REPLACE_EXISTING on
	// Windows), atomically: there is never a moment with no key file.
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// ReadPublic reads a public key for --key. It accepts the .pub file or the private key's path
// (the usual thing to type, ~/.ssh/id_ed25519), in which case it reads the .pub beside it.
func ReadPublic(path string) (string, error) {
	if !strings.HasSuffix(path, ".pub") {
		if _, err := os.Stat(path + ".pub"); err == nil {
			path += ".pub"
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	key, comment, _, _, err := ssh.ParseAuthorizedKey(data)
	if err != nil {
		// A private key with no .pub beside it: take the public half from the key itself.
		if !strings.HasSuffix(path, ".pub") {
			if pub, perr := PublicFromPrivate(path); perr == nil {
				return pub, nil
			} else if _, ok := perr.(*ssh.PassphraseMissingError); ok {
				return "", fmt.Errorf("%s is passphrase-protected and has no .pub beside it; "+
					"create one with: ssh-keygen -y -f %s > %s.pub", path, path, path)
			}
		}
		return "", fmt.Errorf("%s is not an SSH public key: %w", path, err)
	}
	out := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	if comment != "" {
		out += " " + comment
	}
	return out, nil
}

// BridgedMarker is the file ssh-proxy leaves beside an --identity-out key once the SSM plugin is
// running, so the TUI can tell a session that started from one that never did.
const BridgedMarker = "bridged"
