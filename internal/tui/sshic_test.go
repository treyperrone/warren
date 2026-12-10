package tui

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestSSHICArgsUseOnlyTheEphemeralKeyAndTheProxy(t *testing.T) {
	args := sshICArgs("/opt/warren", "i-0abc", "ubuntu", "/tmp/w/id")
	line := strings.Join(args, " ")
	for _, want := range []string{
		`-o IdentityFile="/tmp/w/id"`,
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

func TestSSHFailureOnlyCountsSSHsOwnErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	ok := exec.Command("sh", "-c", "exit 1").Run()
	if sshFailure(ok, "Connection to i-0abc closed.") != nil {
		t.Error("a remote shell exiting 1 is a finished session, not a failed connection")
	}
	bad := exec.Command("sh", "-c", "exit 255").Run()
	if err := sshFailure(bad, "warren ssh-proxy: denied"); err == nil || err.Error() != "warren ssh-proxy: denied" {
		t.Errorf("exit 255: got %v", err)
	}
	if sshFailure(nil, "x") != nil {
		t.Error("nil in, error out")
	}
}

func TestProxyLinePrefersWarrensExplanation(t *testing.T) {
	b := &tailBuffer{max: 4096}
	_, _ = b.Write([]byte("warren ssh-proxy: this role can't push SSH keys\nkex_exchange_identification: Connection closed by remote host\nConnection closed by UNKNOWN port 65535\n"))
	if got := b.proxyLine(); got != "warren ssh-proxy: this role can't push SSH keys" {
		t.Errorf("proxyLine = %q", got)
	}
	plain := &tailBuffer{max: 64}
	_, _ = plain.Write([]byte("ssh: Could not resolve hostname\n"))
	if got := plain.proxyLine(); got != "ssh: Could not resolve hostname" {
		t.Errorf("fallback = %q", got)
	}
}
