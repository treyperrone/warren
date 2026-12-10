package main

import (
	"strings"
	"testing"

	"github.com/treyperrone/warren/internal/browser"
)

func TestParseSSHProxyArgs(t *testing.T) {
	a, err := parseSSHProxyArgs([]string{"my-box", "--user", "ubuntu"})
	if err != nil || a.target != "my-box" || a.user != "ubuntu" || a.key != keyEphemeral {
		t.Fatalf("got %+v, %v", a, err)
	}
	a, err = parseSSHProxyArgs([]string{"corp-admin", "web-01", "--key", "~/.ssh/id_ed25519", "--identity-out", "/x"})
	if err != nil || a.instance != "web-01" || a.key != "~/.ssh/id_ed25519" || a.identityOut != "/x" {
		t.Fatalf("got %+v, %v", a, err)
	}
	for _, bad := range [][]string{{}, {"a", "b", "c"}, {"x", "--user"}, {"x", "--bogus"}} {
		if _, err := parseSSHProxyArgs(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestPickSSHUserOrder(t *testing.T) {
	tags := map[string]string{sshUserTag: "admin"}
	cases := []struct{ flag, fav, want string }{
		{"kali", "ubuntu", "kali"},
		{"", "ubuntu", "ubuntu"},
		{"", "", "admin"},
	}
	for _, c := range cases {
		if got := pickSSHUser(c.flag, c.fav, tags); got != c.want {
			t.Errorf("pick(%q,%q) = %q, want %q", c.flag, c.fav, got, c.want)
		}
	}
	if got := pickSSHUser("", "", nil); got != defaultSSHUser {
		t.Errorf("no hints: %q", got)
	}
}

func TestSSHConfigBlock(t *testing.T) {
	fav := browser.Favorite{Nickname: "lab-box", InstanceName: "lab"}
	block := sshConfigBlock(fav, "ubuntu", "", "/usr/local/bin/warren", "linux")
	for _, want := range []string{
		"Host lab-box\n",
		"  User ubuntu\n",
		"  IdentitiesOnly yes\n",
		`  ProxyCommand "/usr/local/bin/warren" ssh-proxy lab-box --user %r` + "\n",
		"  ControlMaster auto\n",
		"/.ssh/warren/lab-box\n",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("block lacks %q:\n%s", want, block)
		}
	}
	if strings.Contains(sshConfigBlock(fav, "u", "", "w", "windows"), "ControlMaster") {
		t.Error("Windows OpenSSH has no ControlMaster; the block must leave it out")
	}
	withKey := sshConfigBlock(fav, "u", "/k/id_ed25519.pub", "w", "linux")
	if !strings.Contains(withKey, "IdentityFile /k/id_ed25519\n") || !strings.Contains(withKey, `--key "/k/id_ed25519.pub"`) {
		t.Errorf("long-lived key block:\n%s", withKey)
	}
}

func TestHasHostBlock(t *testing.T) {
	cfg := "Host other\n  User x\nhost  a lab-box b\n"
	if !hasHostBlock(cfg, "lab-box") {
		t.Error("missed a Host line listing several names")
	}
	if hasHostBlock(cfg, "lab") {
		t.Error("matched a prefix")
	}
}
