package tui

import (
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	awsint "github.com/treyperrone/warren/internal/aws"
	"github.com/treyperrone/warren/internal/tunnel"
)

func TestSSHICArgsUseOnlyTheEphemeralKeyAndTheProxy(t *testing.T) {
	args, err := sshICArgs("/opt/warren", "i-0abc", "ubuntu", "/tmp/w/id", "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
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

func TestTailBufferKeepsTheTail(t *testing.T) {
	small := &tailBuffer{max: 8}
	_, _ = small.Write([]byte("0123456789abcdef"))
	if got := small.proxyLine(); got != "89abcdef" {
		t.Errorf("trimmed tail = %q", got)
	}
}

func TestSSHFailureOnlyCountsSSHsOwnErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	ok := exec.Command("sh", "-c", "exit 1").Run()
	if sshFailure(ok, "Connection to i-0abc closed.", true) != nil {
		t.Error("a remote shell exiting 1 is a finished session, not a failed connection")
	}
	bad := exec.Command("sh", "-c", "exit 255").Run()
	if err := sshFailure(bad, "warren ssh-proxy: denied", true); err == nil || err.Error() != "warren ssh-proxy: denied" {
		t.Errorf("exit 255: got %v", err)
	}
	if sshFailure(nil, "x", true) != nil {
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

func TestSelectInstanceKeepsTagsForTheSSHUserTag(t *testing.T) {
	m := platformListModel(t)
	m.instances[1].Tags["ssh-user"] = "kali"
	m.selectInstance("i-0lin")
	if m.selInstance == nil || m.selInstance.Tags["ssh-user"] != "kali" {
		t.Fatalf("selected instance lost its tags: %+v", m.selInstance)
	}
}

func TestConnTypeListKeepsRDPOnRowTwo(t *testing.T) {
	m := platformListModel(t)
	m.selectInstance("i-0lin")
	items := m.list.Items()
	if it, ok := items[2].(item); !ok || it.value != "rdp" {
		t.Errorf("row 2 is %v; a paused RDP favorite parks the cursor there", items[2])
	}
	var found bool
	for _, li := range items {
		if it, ok := li.(item); ok && it.value == connSSHIC {
			found = true
		}
	}
	if !found {
		t.Error("SSH (Instance Connect) is not offered")
	}
}

func TestSSHICArgsTurnOffConnectionSharing(t *testing.T) {
	args, _ := sshICArgs("w", "i-1", "u", "k", "us-east-1")
	line := strings.Join(args, " ")
	for _, want := range []string{"ControlMaster=no", "ControlPath=none"} {
		if !strings.Contains(line, want) {
			t.Errorf("%q lacks %q: a user's Host * ControlPersist would hang warren's screen", line, want)
		}
	}
}

func TestSSHFailureCountsAKilledSSH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh and signals")
	}
	killed := exec.Command("sh", "-c", "kill -TERM $$").Run()
	if sshFailure(killed, "", true) == nil {
		t.Error("an ssh killed by a signal was reported as a good session")
	}
}

func TestSSHFailureIgnoresWaitDelay(t *testing.T) {
	if sshFailure(exec.ErrWaitDelay, "Connection to i-0abc closed.", true) != nil {
		t.Error("ssh exited 0 and only a leftover process held stderr: that is a finished session")
	}
}

func TestSSHICArgsEscapePercentAndRefuseShellSyntax(t *testing.T) {
	args, err := sshICArgs("/opt/w%x/warren", "i-1", "u", "/tmp/a%d/id", "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(args, " ")
	if !strings.Contains(line, "/opt/w%%x/warren") || !strings.Contains(line, "/tmp/a%%d/id") {
		t.Errorf("%% not doubled for ssh token expansion: %s", line)
	}
	for _, bad := range []string{"/tmp/$HOME/id", "/tmp/`id`/k", `/tmp/a"b/k`} {
		if _, err := sshICArgs("/w", "i-1", "u", bad, "us-east-1"); err == nil {
			t.Errorf("%q accepted into a shell-run ProxyCommand", bad)
		}
	}
}

func TestUserListOffersTheTaggedUserFirstButKeepsTheRest(t *testing.T) {
	m := platformListModel(t)
	m.instances[1].Tags["ssh-user"] = "kali"
	m.selectInstance("i-0lin")
	m.selectConnType(connSSHIC)
	items := m.list.Items()
	if it := items[0].(item); it.value != "kali" {
		t.Errorf("first row %q, want the tagged user", it.value)
	}
	if len(items) < 3 {
		t.Error("the other users must stay selectable (a role may pin ec2:osuser to one of them)")
	}
}

func TestTaggedUserIsNotListedTwice(t *testing.T) {
	m := platformListModel(t)
	m.instances[1].Tags["ssh-user"] = "ubuntu"
	m.selectInstance("i-0lin")
	m.selectConnType(connSSHIC)
	n := 0
	for _, li := range m.list.Items() {
		if li.(item).value == "ubuntu" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("ubuntu listed %d times", n)
	}
}

func TestSSHICNeedsReauth(t *testing.T) {
	for _, msg := range []string{
		"warren ssh-proxy: no AWS credentials (use a favorite, or run inside `warren shell`): x",
		"warren ssh-proxy: StartSession: ExpiredTokenException: expired",
	} {
		if !sshICNeedsReauth(errors.New(msg)) {
			t.Errorf("%q should lead to a re-auth", msg)
		}
	}
	if sshICNeedsReauth(errors.New("warren ssh-proxy: this role can't push SSH keys")) || sshICNeedsReauth(nil) {
		t.Error("a denial is not fixed by signing in again")
	}
}

// A re-auth resumes by m.connType; a starter that does not set it resumed as whatever ran last.
func TestStartersSetTheirOwnConnType(t *testing.T) {
	m := platformListModel(t)
	m.selectInstance("i-0lin")
	m.awsSess = &awsint.Session{Label: "x"}
	m.connType = kindSSHIC
	_ = m.startSSH("ubuntu")
	if m.connType != tunnel.KindSSH {
		t.Errorf("after startSSH connType = %q", m.connType)
	}
	m.connType = kindSSHIC
	_ = m.startRDP()
	if m.connType != tunnel.KindRDP {
		t.Errorf("after startRDP connType = %q", m.connType)
	}
}

func TestExit255IsOnlyAFailureWithAnSSHError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	e255 := exec.Command("sh", "-c", "exit 255").Run()
	if sshFailure(e255, "Connection to i-0abc closed.", true) != nil {
		t.Error("a remote command exiting 255 is a finished session")
	}
	for _, l := range []string{"Connection to i-0abc closed by remote host.", "client_loop: send disconnect: Broken pipe"} {
		if sshFailure(e255, l, true) == nil {
			t.Errorf("%q is a dropped connection, not a finished session", l)
		}
	}
	if sshFailure(e255, "ubuntu@i-0abc: Permission denied (publickey).", true) == nil {
		t.Error("ssh's own error with 255 is a failed connection")
	}
}

func TestSSHICArgsDisableTheAgent(t *testing.T) {
	args, _ := sshICArgs("w", "i-1", "u", "k", "us-east-1")
	if !strings.Contains(strings.Join(args, " "), "IdentityAgent=none") {
		t.Error("agent keys matching a Host * IdentityFile would be offered before the one-time key")
	}
}

func TestSSHICDoneClearsLoading(t *testing.T) {
	m := platformListModel(t)
	m.loading = true
	next, _ := m.Update(msgSSHICDone{name: "x", user: "u"})
	if next.(*Model).loading {
		t.Error("the TUI stays on loading… after a resumed Instance Connect session")
	}
}

func TestExit255BeforeTheBridgeIsAFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	e255 := exec.Command("sh", "-c", "exit 255").Run()
	if sshFailure(e255, "Bad owner or permissions on /home/u/.ssh/config", false) == nil {
		t.Error("ssh failing before any session was reported as a finished session")
	}
}

func TestExit255WithSSHsOwnFinalLines(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	e255 := exec.Command("sh", "-c", "exit 255").Run()
	reason := "Received disconnect from UNKNOWN port 65535:2: Too many authentication failures"
	for out, want := range map[string]string{
		reason + "\r\nDisconnected from UNKNOWN port 65535\r\n":                                     reason,
		"Disconnected from UNKNOWN port 65535\n":                                                    "Disconnected from UNKNOWN port 65535",
		"Unable to negotiate with UNKNOWN port 65535: no matching host key type found.\n":           "Unable to negotiate with UNKNOWN port 65535: no matching host key type found.",
		"warren ssh-proxy: denied\nConnection closed by UNKNOWN port 65535\n":                       "warren ssh-proxy: denied",
		"Connection timed out during banner exchange\nConnection to UNKNOWN port 65535 timed out\n": "Connection to UNKNOWN port 65535 timed out",
		"ssh_dispatch_run_fatal: Connection to UNKNOWN port 65535: incorrect signature\n":           "ssh_dispatch_run_fatal: Connection to UNKNOWN port 65535: incorrect signature",
		"Timeout, server i-0abc not responding.\n":                                                  "Timeout, server i-0abc not responding.",
	} {
		tail := &tailBuffer{max: 4096}
		_, _ = tail.Write([]byte(out))
		if err := sshFailure(e255, tail.proxyLine(), true); err == nil || err.Error() != want {
			t.Errorf("%q: got %v, want %q", out, err, want)
		}
	}
}

func TestSSHUserListStartsOnTheFirstRow(t *testing.T) {
	m := platformListModel(t)
	m.selInstance = &awsint.Instance{ID: "i-0abc", Name: "box", Tags: map[string]string{sshUserTag: "kali"}}
	m.buildConnTypeList()
	for i, it := range m.list.Items() {
		if it.(item).value == connSSHIC {
			m.list.Select(i)
		}
	}
	_ = m.selectConnType(connSSHIC)
	if got := m.list.SelectedItem().(item).value; got != "kali" {
		t.Errorf("the highlighted user is %q, want the ssh-user tag's", got)
	}
}

func TestIdentitySlugNeverStartsWithADash(t *testing.T) {
	m := modelWithSSOSession(t)
	m.awsSess = &awsint.Session{RoleName: "AdminRole"}
	m.selAccount = &awsint.Account{ID: "123456789012", Name: "開発"}
	if got := m.identitySlug(); got != "123456789012-adminrole" {
		t.Errorf("got %q", got)
	}
	m.selAccount.Name = "Corp Lab"
	if got := m.identitySlug(); got != "corp-lab-adminrole" {
		t.Errorf("got %q", got)
	}
}

func TestSSHICArgsPinTheRegionAndLogLevel(t *testing.T) {
	args, err := sshICArgs("/w", "i-1", "u", "/k", "eu-west-1")
	if err != nil {
		t.Fatal(err)
	}
	if j := strings.Join(args, " "); !strings.Contains(j, "--endpoint-region eu-west-1") || !strings.Contains(j, "LogLevel=INFO") {
		t.Errorf("a shell startup file or a Host * block would win: %s", j)
	}
	if _, err := sshICArgs("/w", "i-1", "u", "/k", "x;id"); err == nil {
		t.Error("a region with shell syntax reached the ProxyCommand")
	}
}

func TestExit255WithNoOutputIsAFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	if sshFailure(exec.Command("sh", "-c", "exit 255").Run(), "", true) == nil {
		t.Error("ssh failing silently was reported as a finished session")
	}
}
