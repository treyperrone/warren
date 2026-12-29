package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	awsint "github.com/treyperrone/warren/internal/aws"
	"github.com/treyperrone/warren/internal/awsexec"
	"github.com/treyperrone/warren/internal/browser"
	"github.com/treyperrone/warren/internal/credserver"
	"github.com/treyperrone/warren/internal/sshkey"
)

func TestParseSSHProxyArgs(t *testing.T) {
	a, err := parseSSHProxyArgs([]string{"my-box", "--user", "ubuntu"})
	if err != nil || a.target != "my-box" || a.user != "ubuntu" || a.key != "" {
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
		if got, _ := pickSSHUser(c.flag, c.fav, tags); got != c.want {
			t.Errorf("pick(%q,%q) = %q, want %q", c.flag, c.fav, got, c.want)
		}
	}
	if got, src := pickSSHUser("", "", nil); got != defaultSSHUser || src != "the default" {
		t.Errorf("no hints: %q", got)
	}
}

func TestSSHConfigBlock(t *testing.T) {
	fav := browser.Favorite{Nickname: "lab-box", InstanceName: "lab"}
	// The runner's own OS: the block's paths are under its real home directory, which on
	// Windows has backslashes that only a Windows block may contain.
	block, err := sshConfigBlock(fav, "ubuntu", "", "/usr/local/bin/warren", runtime.GOOS)
	if err != nil {
		t.Fatal(err)
	}
	wants := []string{
		"Host lab-box\n",
		"  User ubuntu\n",
		"  IdentitiesOnly yes\n",
		`  ProxyCommand "/usr/local/bin/warren" ssh-proxy lab-box --user ubuntu` + "\n",
		"/.ssh/warren/lab-box/id\"\n",
		"  StrictHostKeyChecking accept-new\n",
		"/.ssh/warren/lab-box/known_hosts\"\n",
		// Written out, so a later Host * with ControlMaster auto cannot turn sharing on.
		"  ControlMaster no\n",
		"  ControlPath none\n",
	}
	for _, want := range wants {
		if !strings.Contains(block, want) {
			t.Errorf("block lacks %q:\n%s", want, block)
		}
	}
	for _, on := range []string{"ControlMaster auto", "ControlMaster yes", "ControlPersist"} {
		if strings.Contains(block, on) {
			t.Errorf("block enables connection sharing (%s): the first terminal hangs until every shared session closes", on)
		}
	}
	pubPath := filepath.Join(t.TempDir(), "id_ed25519.pub")
	// The runner's own OS: its temp paths are what the block has to escape.
	withKey, err := sshConfigBlock(fav, "u", pubPath, "w", runtime.GOOS)
	if err != nil {
		t.Fatal(err)
	}
	wantID, _ := sshkey.SSHConfigPathFor(strings.TrimSuffix(pubPath, ".pub"), runtime.GOOS)
	wantKey, _ := sshkey.SSHConfigPathFor(pubPath, runtime.GOOS)
	if !strings.Contains(withKey, `IdentityFile "`+wantID+`"`) || !strings.Contains(withKey, `--key "`+wantKey+`"`) {
		t.Errorf("long-lived key block:\n%s", withKey)
	}
}

func TestHasHostBlock(t *testing.T) {
	cfg := "Host other\n  User x\nhost  a lab-box b\n"
	if !hasHostBlock(cfg, "lab-box") {
		t.Error("missed a Host line listing several names")
	}
	for _, c := range []string{"Host=lab-box\n", "Host = LAB-BOX\n", "\tHost\tlab-box\n"} {
		if !hasHostBlock(c, "lab-box") {
			t.Errorf("missed %q", c)
		}
	}
	if !hasHostBlock("Host \"lab-box\"\n", "lab-box") {
		t.Error("a quoted Host entry for the same name was missed")
	}
	if hasHostBlock(cfg, "lab") {
		t.Error("matched a prefix")
	}
}

func TestShadowingWildcards(t *testing.T) {
	cfg := "Host *\n  User trey\nHost *.corp\n  ForwardAgent yes\nHost !x *\n  ServerAliveInterval 5\nHost web\n  User a\n"
	got := shadowingWildcards(cfg, "lab-box")
	if len(got) != 1 || got[0] != "*" {
		t.Errorf("got %q, want only the Host * that sets User", got)
	}
	if g := shadowingWildcards("Host *.corp.internal\n  User jdoe\nHost !lab-box *\n  User x\n", "lab-box"); len(g) != 0 {
		t.Errorf("patterns that never match lab-box were reported: %q", g)
	}
	if g := shadowingWildcards("StrictHostKeyChecking yes\nHost web\n  User a\n", "lab-box"); len(g) != 1 {
		t.Errorf("options before the first Host line apply to every host; got %q", g)
	}
}

func TestIsInstanceIDRejectsManagedInstances(t *testing.T) {
	for _, ok := range []string{"i-0123abcd", "i-0123456789abcdef0"} {
		if !isInstanceID(ok) {
			t.Errorf("%s rejected", ok)
		}
	}
	for _, bad := range []string{"mi-0123456789abcdef0", "web-01", "i-web-prod", "i-x/../../foo", "i-0123abc"} {
		if isInstanceID(bad) {
			t.Errorf("%s accepted as an EC2 instance id", bad)
		}
	}
}

func TestResetKnownHostsOnRepave(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	kh := knownHostsPath("box")
	if err := resetKnownHostsOnRepave("box", "i-1"); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(kh, []byte("host key\n"), 0o600)
	if err := resetKnownHostsOnRepave("box", "i-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kh); err != nil {
		t.Error("same instance: known_hosts must be kept, so a changed key on it is still refused")
	}
	if err := resetKnownHostsOnRepave("box", "i-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kh); !os.IsNotExist(err) {
		t.Error("new instance id (repave): known_hosts should be emptied")
	}
}

func TestAbsPathResolvesRelativeKeys(t *testing.T) {
	if got := absPath("keys/id"); !filepath.IsAbs(got) {
		t.Errorf("absPath(keys/id) = %q; ssh would resolve it from wherever it runs", got)
	}
}

// The proxy launched by the TUI must use the role the TUI serves, never a [default] profile that
// happens to sit in ~/.aws/credentials: the SDK would consult that before a container endpoint.
func TestAmbientSessionPrefersWarrensEndpointOverADefaultProfile(t *testing.T) {
	// AWS_SHARED_CREDENTIALS_FILE, not HOME: the SDK computes its default path once, at package
	// init, so a test's HOME is never consulted. The variable stands in for ~/.aws/credentials.
	creds := filepath.Join(t.TempDir(), "credentials")
	_ = os.WriteFile(creds, []byte("[default]\naws_access_key_id = AKIADEFAULTWRONG\naws_secret_access_key = x\n"), 0o600)
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE", "AWS_CONFIG_FILE"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", creds)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv(awsexec.SessionLabelVar, "corp/Admin") // awsexec.Env sets it beside the endpoint

	srv, err := credserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.Set(&awsint.Session{AccessKeyID: "ASIACHOSENROLE", SecretAccessKey: "s", SessionToken: "t",
		Expires: time.Now().Add(time.Hour)})
	for _, kv := range srv.Env() {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}

	sess, err := ambientSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.AccessKeyID != "ASIACHOSENROLE" {
		t.Errorf("got %s: the [default] profile won over the role warren served", sess.AccessKeyID)
	}

	// The same endpoint variable without warren's label is a platform's (CloudShell, EKS): the
	// user's own profile wins there, as it does for the aws CLI.
	os.Unsetenv(awsexec.SessionLabelVar)
	if sess, err = ambientSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sess.AccessKeyID != "AKIADEFAULTWRONG" {
		t.Errorf("got %s: ~/.aws was ignored on an endpoint warren doesn't serve", sess.AccessKeyID)
	}
}

func TestIsDenied(t *testing.T) {
	if !isDenied(errors.New("api error UnauthorizedOperation: You are not authorized")) {
		t.Error("UnauthorizedOperation not recognised")
	}
	if isDenied(errors.New("api error RequestLimitExceeded: throttled")) {
		t.Error("throttling treated as a permission problem; it would silently drop the ssh-user tag")
	}
}

func TestHasInclude(t *testing.T) {
	if !hasInclude("Include config.d/*\nHost x\n") || hasInclude("Host x\n  User y\n") {
		t.Error("Include detection")
	}
}

func TestKeyNamedEphemeralIsAPath(t *testing.T) {
	a, err := parseSSHProxyArgs([]string{"box", "--key", "ephemeral"})
	if err != nil || a.key != "ephemeral" {
		t.Fatalf("%+v %v: a --key value must always be a path", a, err)
	}
}

func TestValidNickname(t *testing.T) {
	for _, ok := range []string{"corp-lab-adminrole", "web.01", "a_b", "_lab-admin-web-sshic", "a..b"} {
		if !validNickname(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"..", ".", "-oProxyCommand=x", "x;id", "$(id)", "a/b", `a\b`, "", "a b"} {
		if validNickname(bad) {
			t.Errorf("%q accepted as an ssh Host, file name and ProxyCommand word", bad)
		}
	}
}

// A backgrounded master would keep the ProxyCommand, and the first ssh's stderr, alive after
// that ssh exits: `out=$(ssh box cmd 2>&1)` would hang for the persist time.
func TestSSHConfigBlockHasNoControlPersist(t *testing.T) {
	block, err := sshConfigBlock(browser.Favorite{Nickname: "b", InstanceName: "b"}, "u", "", "/w", runtime.GOOS)
	if err != nil || strings.Contains(block, "ControlPersist") {
		t.Errorf("block sets ControlPersist (%v):\n%s", err, block)
	}
}

func TestSSHConfigBlockKeepsKeysOutOfTheAgent(t *testing.T) {
	block, _ := sshConfigBlock(browser.Favorite{Nickname: "b", InstanceName: "b"}, "u", "", "/w", runtime.GOOS)
	if !strings.Contains(block, "AddKeysToAgent no") {
		t.Error("each one-time key would be added to the agent and pile up there")
	}
}

func TestSameFile(t *testing.T) {
	d := t.TempDir()
	a := filepath.Join(d, "a")
	_ = os.WriteFile(a, nil, 0o600)
	link := filepath.Join(d, "link")
	if os.Symlink(a, link) == nil && !sameFile(a, link) {
		t.Error("a symlink to the same binary is the same file")
	}
	b := filepath.Join(d, "b")
	_ = os.WriteFile(b, nil, 0o600)
	if sameFile(a, b) {
		t.Error("two binaries are not the same file")
	}
}

func TestSSHConfigBlockEscapesForTheTargetOS(t *testing.T) {
	block, err := sshConfigBlock(browser.Favorite{Nickname: "b", InstanceName: "b"}, "u", "", `C:\Program Files\warren\warren.exe`, "windows")
	if err != nil || !strings.Contains(block, `"C:/Program Files/warren/warren.exe"`) {
		t.Errorf("windows block (%v):\n%s", err, block)
	}
}

func TestHostPatternsMatch(t *testing.T) {
	for _, c := range []struct {
		pats []string
		want bool
	}{
		{[]string{"*"}, true}, {[]string{"*.corp"}, false}, {[]string{"lab-*"}, true},
		{[]string{"!lab-box", "*"}, false}, {[]string{`"LAB-BOX"`}, true},
	} {
		if got := hostPatternsMatch(c.pats, "lab-box"); got != c.want {
			t.Errorf("%q: %v", c.pats, got)
		}
	}
}

func TestOnlyMatchAllCountsAsShadowing(t *testing.T) {
	if g := shadowingWildcards("Match host github.com\n  IdentityFile ~/.ssh/gh\n", "lab-box"); len(g) != 0 {
		t.Errorf("a Match block that can't be judged was reported: %q", g)
	}
	if g := shadowingWildcards("Match all\n  User x\n", "lab-box"); len(g) != 1 {
		t.Errorf("Match all applies to every host; got %q", g)
	}
}

// ssh runs the ProxyCommand through the login shell, whose startup file can export these again.
func TestServedCredentialsBeatAShellStartupFile(t *testing.T) {
	srv, err := credserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.Set(&awsint.Session{AccessKeyID: "ASIACHOSENROLE", SecretAccessKey: "s", SessionToken: "t",
		Expires: time.Now().Add(time.Hour)})
	for _, k := range []string{"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE", "AWS_SESSION_TOKEN", "AWS_DEFAULT_REGION"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	for _, kv := range append(srv.Env(), awsexec.SessionLabelVar+"=x", "AWS_PROFILE=work", "AWS_DEFAULT_PROFILE=work",
		"AWS_ACCESS_KEY_ID=AKIAWRONG", "AWS_SECRET_ACCESS_KEY=x", "AWS_REGION=eu-central-1",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI=/wrong", "AWS_WEB_IDENTITY_TOKEN_FILE=/wrong", "AWS_ROLE_ARN=wrong",
		"AWS_ACCESS_KEY=AKIAWRONG", "AWS_SECRET_KEY=x") {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	a, err := parseSSHProxyArgs([]string{"i-0123456789abcdef0", "--endpoint-region", "us-west-2"})
	if err != nil {
		t.Fatal(err)
	}
	useServedCredentials(a.endpointRegion)
	sess, err := ambientSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.AccessKeyID != "ASIACHOSENROLE" || sess.Region != "us-west-2" {
		t.Errorf("got %s in %s, want the served role in us-west-2", sess.AccessKeyID, sess.Region)
	}
}

// A profile or key pair inside `warren shell` may come from the shell's startup file, so neither
// it nor the role on the label may be used silently.
func TestAmbientSessionRefusesAnotherIdentityInsideWarrenShell(t *testing.T) {
	for _, k := range chosenIdentityVars {
		t.Run(k, func(t *testing.T) {
			for _, other := range chosenIdentityVars {
				t.Setenv(other, "")
			}
			t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "http://127.0.0.1:1/unused")
			t.Setenv(awsexec.SessionLabelVar, "lab/ReadOnly")
			t.Setenv(k, "work")
			_, err := ambientSession(context.Background())
			if err == nil || !strings.Contains(err.Error(), k) || !strings.Contains(err.Error(), "lab/ReadOnly") {
				t.Errorf("got %v, want a refusal naming %s and the role", err, k)
			}
		})
	}
}

func TestAmbientSessionInWarrenShellUsesTheServedRole(t *testing.T) {
	srv, err := credserver.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.Set(&awsint.Session{AccessKeyID: "ASIACHOSENROLE", SecretAccessKey: "s", SessionToken: "t",
		Expires: time.Now().Add(time.Hour)})
	for _, k := range append(append([]string{"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"}, chosenIdentityVars...), platformIdentityVars...) {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	// The profile the shell was opened for, on a machine with a role of its own.
	for _, kv := range append(srv.Env(), awsexec.SessionLabelVar+"=profile:work", "AWS_PROFILE=work", "AWS_REGION=us-east-1",
		"AWS_WEB_IDENTITY_TOKEN_FILE=/wrong", "AWS_ROLE_ARN=arn:aws:iam::123456789012:role/pod") {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	sess, err := ambientSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sess.AccessKeyID != "ASIACHOSENROLE" {
		t.Errorf("got %s, want the role the shell was opened for", sess.AccessKeyID)
	}

	// The same name from the project's own config file can be another account.
	t.Setenv("AWS_PROFILE", "work")
	t.Setenv("AWS_CONFIG_FILE", "/project/aws/config")
	if _, err := ambientSession(context.Background()); err == nil {
		t.Error("connected although AWS_CONFIG_FILE may give the profile name another meaning")
	}
}
