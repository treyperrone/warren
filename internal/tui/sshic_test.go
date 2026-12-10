package tui

import (
	"strings"
	"testing"
)

func TestSSHICArgsUseOnlyTheEphemeralKeyAndTheProxy(t *testing.T) {
	args := sshICArgs("/opt/warren", "i-0abc", "ubuntu", "/tmp/w/id")
	line := strings.Join(args, " ")
	for _, want := range []string{
		"-o IdentityFile=/tmp/w/id",
		"IdentitiesOnly=yes",
		`ProxyCommand="/opt/warren" ssh-proxy i-0abc --user ubuntu --identity-out "/tmp/w/id"`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("%q lacks %q", line, want)
		}
	}
	for _, a := range args {
		if a == "-i" {
			t.Error("-i drops a key file that does not exist yet; use -o IdentityFile")
		}
	}
	if args[len(args)-1] != "ubuntu@i-0abc" {
		t.Errorf("destination %q", args[len(args)-1])
	}
}

func TestTailBufferKeepsTheLastLine(t *testing.T) {
	b := &tailBuffer{max: 64}
	_, _ = b.Write([]byte("first line\nwarren ssh-proxy: denied\n"))
	if got := b.lastLine(); got != "warren ssh-proxy: denied" {
		t.Errorf("lastLine = %q", got)
	}
	small := &tailBuffer{max: 8}
	_, _ = small.Write([]byte("0123456789abcdef"))
	if got := small.lastLine(); got != "89abcdef" {
		t.Errorf("trimmed tail = %q", got)
	}
}
