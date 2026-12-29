package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/aws/aws-sdk-go-v2/config"

	awsint "github.com/treyperrone/warren/internal/aws"
	"github.com/treyperrone/warren/internal/awscfg"
	"github.com/treyperrone/warren/internal/awsexec"
	"github.com/treyperrone/warren/internal/browser"
	"github.com/treyperrone/warren/internal/homedir"
	"github.com/treyperrone/warren/internal/sshkey"
	"github.com/treyperrone/warren/internal/tunnel"
)

// sshUserTag is the instance tag that names the OS user to log in as, so a box whose AMI uses
// "admin" or "kali" connects without anyone having to remember which.
const sshUserTag = browser.SSHUserTag

// defaultSSHUser is the last resort: the Amazon Linux user, the commonest AMI.
const defaultSSHUser = "ec2-user"

type sshProxyArgs struct {
	target      string // a favorite nickname, or an instance id
	instance    string // an instance id or Name tag, when target is a favorite without one
	user        string
	key         string // "" (the default: a fresh key for this connection), or a long-lived key's path
	identityOut string // where the ephemeral private key is written for ssh to read

	// endpointRegion is passed by the TUI: use only the credentials its endpoint serves, in this
	// region. See useServedCredentials.
	endpointRegion string
}

func parseSSHProxyArgs(args []string) (sshProxyArgs, error) {
	var a sshProxyArgs
	var positional []string
	for i := 0; i < len(args); i++ {
		flag := args[i]
		value := func() (string, error) {
			if i+1 >= len(args) || args[i+1] == "" {
				return "", fmt.Errorf("%s needs a value", flag)
			}
			i++
			return args[i], nil
		}
		var err error
		switch flag {
		case "--user", "-l":
			a.user, err = value()
		case "--key":
			a.key, err = value()
		case "--identity-out":
			a.identityOut, err = value()
		case "--endpoint-region":
			a.endpointRegion, err = value()
		default:
			if strings.HasPrefix(flag, "-") {
				return a, fmt.Errorf("unknown flag %q", flag)
			}
			positional = append(positional, flag)
		}
		if err != nil {
			return a, err
		}
	}
	switch len(positional) {
	case 0:
		return a, errors.New("ssh-proxy needs a favorite or an instance id, e.g. warren ssh-proxy my-box")
	case 1:
		a.target = positional[0]
	case 2:
		a.target, a.instance = positional[0], positional[1]
	default:
		return a, fmt.Errorf("ssh-proxy takes a target and at most one instance, got: %s", strings.Join(positional, " "))
	}
	return a, nil
}

// runSSHProxy is `warren ssh-proxy`: an ssh ProxyCommand that reaches an instance through
// AWS-StartSSHSession instead of a forwarded port. It pushes a key with EC2 Instance Connect,
// then bridges the SSM session to its own stdin/stdout for ssh to talk through.
//
// Its stdout is ssh's wire, so nothing but the session may be written there. Diagnostics go
// to stderr, which ssh shows the user.
func runSSHProxy(ctx context.Context, args []string) int {
	a, err := parseSSHProxyArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
		return 2
	}

	fav, isFavorite := favoriteByNickname(a.target)
	// Validated before anything touches a key file: the target names that file, and an
	// argument that is neither a favorite nor an instance id must not get that far.
	if !isFavorite {
		switch {
		case strings.HasPrefix(a.target, "mi-"):
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: %s is an SSM managed instance; EC2 Instance Connect needs an EC2 instance (i-…)\n", a.target)
			return 2
		case !isInstanceID(a.target):
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: %q is not a favorite or an instance id (i-…)\n", a.target)
			return 2
		case a.instance != "":
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: a second argument (%s) only follows a favorite, not an instance id\n", a.instance)
			return 2
		}
	} else if !validNickname(a.target) {
		// Checked for every favorite, whatever --key says: its name also builds the paths of
		// its known_hosts and instance files, and the config file is hand-editable.
		fmt.Fprintf(os.Stderr, "warren ssh-proxy: favorite %q can't name a file (letters, digits, _ . -)\n", a.target)
		return 2
	}

	// Take hold of the shared key file before anything slow (SSO, DescribeInstances): ssh may
	// already have read an existing key, and the last other connection closing in the meantime
	// would delete it and leave this one to sign with a different key.
	var keyConn *sshkey.Conn
	if a.key == "" && !isFavorite && a.identityOut == "" {
		// A one-time key for a bare instance id would go to a path no ssh config names, and be
		// pushed for a user ssh may not log in as: the login can only fail. The TUI passes
		// --identity-out; by hand, use a favorite with ssh-config, or --key.
		fmt.Fprintf(os.Stderr, "warren ssh-proxy: with an instance id, give --key <your key> (or use a favorite and `warren ssh-config`): "+
			"a one-time key would be written where ssh doesn't look\n")
		return 2
	}
	if a.key == "" {
		out := a.identityOut
		if out == "" {
			out = defaultIdentityPath(a.target)
		}
		if a.identityOut != "" {
			keyConn, err = sshkey.JoinExisting(out)
		} else {
			keyConn, err = sshkey.Join(out)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
			return 1
		}
		if a.identityOut != "" {
			keyConn.Private() // the TUI's per-connection path: nobody else reads it
		}
	}
	// The plugin, once started, is killed too: os.Exit in the handler would otherwise leave it
	// holding ssh's pipes.
	// One mutex orders "signal arrives" against "plugin starts": the handler either finds the
	// plugin already started (and kills it) or marks stopping before Start can run, so a SIGHUP
	// during the AWS calls or mid-Start never leaves a plugin running behind an exited proxy.
	var (
		mu       sync.Mutex
		plugin   *os.Process
		stopping bool
	)
	stopSignals := onSignal(func() {
		mu.Lock()
		stopping = true
		p := plugin
		mu.Unlock()
		if p != nil {
			// Kill, not a polite signal: in stdio mode the plugin never sends TerminateSession
			// on EOF or on any signal (session-manager-plugin portsession/
			// standardstreamforwarding.go handles neither), so SIGTERM would end it identically.
			// SSM closes the session when the stream drops, exactly as under the aws CLI.
			_ = p.Kill()
		}
		keyConn.Release()
	})
	defer stopSignals()
	// Deferred after stopSignals so it runs FIRST: the handler must still be installed while
	// Release waits out its grace, or ssh's SIGHUP in that window would kill the process
	// mid-cleanup and leave the key behind. (A signal then calls Release too; sync.Once makes
	// it wait for this one to finish.)
	defer keyConn.Release()

	var (
		sess    *awsint.Session
		favUser string
		ref     = a.instance
	)
	if isFavorite {
		sess, _, err = favoriteSession(ctx, fav)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
			return 1
		}
		if ref == "" && fav.InstanceName != awsint.NoName {
			ref = fav.InstanceName
		}
		if ref == "" {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: favorite %s names no instance; give one: warren ssh-proxy %s <instance>\n",
				fav.Nickname, fav.Nickname)
			return 2
		}
		if fav.UsesSSHUser() {
			favUser = fav.SSHUser
		}
	} else {
		// No favorite: use whatever credentials the environment holds. This is the path the
		// TUI takes (it serves credentials to the ssh it launches) and the one that works
		// inside `warren shell` or with an AWS profile.
		if a.endpointRegion != "" {
			useServedCredentials(a.endpointRegion)
		}
		sess, err = ambientSession(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
			return 1
		}
		ref = a.target
	}

	id, tags, err := resolveInstance(ctx, sess, ref)
	if errors.Is(err, errTagsSkipped) {
		err = nil // connect without the tag
		if a.user == "" && favUser == "" {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: note: can't read %s's %s tag (ec2:DescribeInstances denied); "+
				"logging in as ec2-user, pass --user to choose\n", ref, sshUserTag)
		}
	}
	if err != nil {
		// With the user given and the instance named by id, the lookup only fetched the
		// ssh-user tag, which isn't needed: a throttled or failed DescribeInstances shouldn't
		// stop the connection (the TUI always connects this way).
		if (a.user == "" && favUser == "") || !isInstanceID(ref) || errors.Is(err, errNotRunning) {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
			return 1
		}
		id, tags = ref, nil
	}
	user, source := pickSSHUser(a.user, favUser, tags)
	if err := sshkey.CheckUser(user, source); err != nil {
		fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
		return 2
	}
	push := func(pub string) error { return awsint.SendSSHPublicKey(ctx, sess, id, user, pub) }

	if isFavorite && a.instance == "" {
		// Only for the favorite's own instance: an explicit other instance would otherwise
		// wipe the favorite's pinned key on every switch. The favorite's own known_hosts (named by its ssh-config block, whatever the key)
		// follows the instance it resolves to, so a repave (new id, new host key) is a fresh
		// trust-on-first-use, not a hard failure.
		if err := resetKnownHostsOnRepave(a.target, id); err != nil {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: note: %v\n", err)
		}
	}

	// A signal during the lookups: stop before writing a key or opening an SSM session that
	// the exiting handler would leave behind.
	isStopping := func() bool { mu.Lock(); defer mu.Unlock(); return stopping }
	if isStopping() {
		return 1
	}
	if keyConn != nil {
		// Written before the bridge starts; ssh reads a key that did not exist at its startup
		// at login, which happens only once this process is bridging the session.
		if err := keyConn.Push(push); err != nil {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
			return 1
		}
	} else {
		pub, err := sshkey.ReadPublic(absPath(a.key))
		if err != nil {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: --key: %v\n", err)
			return 1
		}
		if err := push(pub); err != nil {
			fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
			return 1
		}
	}

	if isStopping() {
		return 1
	}
	cmd, err := tunnel.SSHSessionCmd(ctx, id, 22, sess)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
		return 1
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Windows OpenSSH ends this process without a signal it can catch, and Windows does not
	// end a dead parent's children: put this process in a kill-on-close job before starting the
	// plugin, so the plugin is in it from its first instruction and dies when this process does.
	// No-op elsewhere.
	bindChildrenToThisProcess()
	mu.Lock()
	if stopping {
		mu.Unlock()
		return 1
	}
	if err := cmd.Start(); err != nil {
		mu.Unlock()
		fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
		return 1
	}
	plugin = cmd.Process
	mu.Unlock()
	if a.identityOut != "" {
		// For the TUI, beside its key: the session reached the bridge. ssh's exit 255 alone
		// can't tell a connection that never started from a remote command that exited 255.
		_ = os.WriteFile(filepath.Join(filepath.Dir(a.identityOut), sshkey.BridgedMarker), nil, 0o600)
	}

	if err := cmd.Wait(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "warren ssh-proxy: %v\n", err)
		return 1
	}
	return 0
}

// onSignal runs cleanup when ssh ends the proxy with a signal, which skips deferred calls.
func onSignal(cleanup func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			cleanup()
			os.Exit(1)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}

// instanceIDPattern is an EC2 instance id: i- and 8 or 17 hex digits. A loose "i-" prefix would
// take a Name tag like "i-web-prod" for an id, and let path syntax through to the key file name.
var instanceIDPattern = regexp.MustCompile(`^i-[0-9a-f]{8}([0-9a-f]{9})?$`)

// isInstanceID accepts EC2 ids only. SSM hybrid ids (mi-) are excluded on purpose: EC2 Instance
// Connect cannot push a key to a managed instance, so one could never connect this way.
func isInstanceID(s string) bool { return instanceIDPattern.MatchString(s) }

// The AWS variables the SDK puts ahead of warren's credential endpoint.
var (
	// chosenIdentityVars are ones a person or a startup file sets to pick an identity.
	chosenIdentityVars = []string{"AWS_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY"}
	// platformIdentityVars come from the machine (EKS, ECS, a CI runner) or only complete one of
	// the above. The SDK reads AWS_ACCESS_KEY and AWS_SECRET_KEY as aliases.
	platformIdentityVars = []string{"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_DEFAULT_PROFILE",
		"AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN"}
)

func unsetAll(names []string) {
	for _, k := range names {
		_ = os.Unsetenv(k)
	}
}

// useServedCredentials removes every AWS setting that could outrank warren's credential endpoint
// and fixes the region. The TUI starts ssh with a clean environment, but ssh runs its ProxyCommand
// through $SHELL -c, and zsh (~/.zshenv) and fish (config.fish) read their startup files even
// then: an exported AWS_PROFILE, key pair or AWS_REGION is back by the time this process starts.
// Only on the TUI's say-so: for the user's own ssh-proxy, ambientSession decides.
func useServedCredentials(region string) {
	unsetAll(chosenIdentityVars)
	unsetAll(platformIdentityVars)
	_ = os.Unsetenv("AWS_DEFAULT_REGION")
	_ = os.Setenv("AWS_REGION", region)
}

// ambientSession resolves credentials and region the way any SDK would: environment, a
// credential endpoint, or AWS_PROFILE.
func ambientSession(ctx context.Context) (*awsint.Session, error) {
	var opts []func(*config.LoadOptions) error
	// Only warren's own endpoint (its children carry WARREN_SESSION, and AWS_PROFILE stripped):
	// CloudShell, ECS and EKS set the same variable, and there ~/.aws is used as the aws CLI would.
	if label := os.Getenv(awsexec.SessionLabelVar); label != "" && os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "" {
		// A shell opened for a named profile, with that same profile set: one identity, no conflict.
		// Not with a config file of its own (a project's direnv), where the name can mean another
		// account; warren's own placeholder for these is already gone, see main().
		if p := os.Getenv("AWS_PROFILE"); p != "" && label == "profile:"+p &&
			os.Getenv("AWS_CONFIG_FILE") == "" && os.Getenv("AWS_SHARED_CREDENTIALS_FILE") == "" {
			_ = os.Unsetenv("AWS_PROFILE")
		}
		// Any other means a different identity than the one on the label: chosen, or put back by
		// the shell's startup file. The two can't be told apart, so stop rather than act as
		// either. (The TUI's are gone by now: see useServedCredentials.)
		for _, k := range chosenIdentityVars {
			if os.Getenv(k) != "" {
				return nil, fmt.Errorf("%s is set inside a warren shell for %s. To connect as that role, unset it "+
					"(if a shell startup file such as ~/.zshenv sets it, remove it there, or put `env -u %s` before "+
					"warren in the ProxyCommand). To use the other identity, run this outside the warren shell", k, label, k)
			}
		}
		unsetAll(platformIdentityVars) // the machine's own role is not the one picked
		// Served by warren (the TUI, warren shell): that endpoint IS the chosen role. main()
		// strips the sentinel that hides ~/.aws from warren's children, and the SDK consults a
		// [default] profile's keys, SSO or credential_process before a container endpoint, so
		// without this a stray default profile would push the key as the wrong identity.
		opts = append(opts, config.WithSharedConfigFiles([]string{}), config.WithSharedCredentialsFiles([]string{}))
	}
	cfg, err := awscfg.Load(ctx, opts...)
	if err != nil {
		return nil, err
	}
	if cfg.Region == "" {
		return nil, errors.New("no AWS region: set AWS_REGION, or use a favorite")
	}
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return nil, fmt.Errorf("no AWS credentials (use a favorite, or run inside `warren shell`): %w", err)
	}
	return &awsint.Session{
		AccessKeyID:     creds.AccessKeyID,
		SecretAccessKey: creds.SecretAccessKey,
		SessionToken:    creds.SessionToken,
		Region:          cfg.Region,
	}, nil
}

// errNotRunning marks a lookup that worked and found no such running instance, as opposed to one
// that failed: the first is an answer, the second can be worked around.
var errNotRunning = errors.New("not found")

// errTagsSkipped: the instance id is usable, but its tags couldn't be read (lookup denied).
var errTagsSkipped = errors.New("instance tags unreadable: ec2:DescribeInstances denied")

// resolveInstance turns an instance id or Name tag into an id, plus the instance's tags.
//
// A name must match exactly one running instance: guessing between two hosts called "kali"
// helps nobody. An id is usable without the lookup, so a role that cannot DescribeInstances
// still connects; it just loses the ssh-user tag.
func resolveInstance(ctx context.Context, sess *awsint.Session, ref string) (string, map[string]string, error) {
	if isInstanceID(ref) {
		inst, ok, err := awsint.DescribeInstance(ctx, sess, ref)
		switch {
		case err != nil && isDenied(err):
			// No DescribeInstances permission: usable without the tag, but say it was skipped,
			// so a caller that must not guess the user (ssh-config) can ask instead.
			return ref, nil, errTagsSkipped
		case err != nil:
			// Throttling, expiry, network: guessing ec2-user here would fail later as a
			// baffling "Permission denied (publickey)".
			return "", nil, fmt.Errorf("looking up %s (needed for its %s tag): %w", ref, sshUserTag, err)
		case !ok:
			return "", nil, fmt.Errorf("%s is not a running instance in %s: %w", ref, sess.Region, errNotRunning)
		}
		return inst.ID, inst.Tags, nil
	}
	instances, err := awsint.ListInstances(ctx, sess)
	if err != nil {
		return "", nil, fmt.Errorf("looking up %s: %w", ref, err)
	}
	var matches []awsint.Instance
	for _, inst := range instances {
		if inst.Name == ref {
			matches = append(matches, inst)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0].ID, matches[0].Tags, nil
	case 0:
		return "", nil, fmt.Errorf("no running instance named %s in %s", ref, sess.Region)
	default:
		return "", nil, fmt.Errorf("%d running instances are named %s; use the instance id", len(matches), ref)
	}
}

// pickSSHUser: --user, then the favorite's saved user, then the instance's ssh-user tag, then
// ec2-user. The explicit choice wins because a role pinning ec2:osuser is the reason to type it.
func pickSSHUser(flag, favUser string, tags map[string]string) (user, source string) {
	switch {
	case flag != "":
		return flag, "--user"
	case favUser != "":
		return favUser, "the favorite"
	case tags[sshUserTag] != "":
		return tags[sshUserTag], "the instance's " + sshUserTag + " tag"
	}
	return defaultSSHUser, "the default"
}

// knownHostsPath is a favorite's own known_hosts file, kept apart from ~/.ssh/known_hosts so
// warren can reset it when the favorite's instance is replaced.
func knownHostsPath(name string) string { return filepath.Join(favoriteDir(name), "known_hosts") }

// resetKnownHostsOnRepave empties a favorite's known_hosts when its Name tag now resolves to a
// different instance id than last time. Favorites follow names across repaves, and a rebuilt box
// has a new host key; without this every repave ends in "REMOTE HOST IDENTIFICATION HAS CHANGED".
// The trust anchor is AWS itself: the id comes from DescribeInstances under the role's
// credentials, so a changed key on the SAME id is still refused.
func resetKnownHostsOnRepave(name, instanceID string) error {
	if err := os.MkdirAll(filepath.Dir(defaultIdentityPath(name)), 0o700); err != nil {
		return err
	}
	// Under the favorite's lock: two connections reading the old id at once would otherwise
	// both reset, and the slower one would delete the pin the faster one just recorded.
	return sshkey.WithLock(defaultIdentityPath(name), func() error { return resetKnownHosts(name, instanceID) })
}

func resetKnownHosts(name, instanceID string) error {
	idFile := filepath.Join(favoriteDir(name), "instance")
	prev, err := os.ReadFile(idFile)
	if err == nil && strings.TrimSpace(string(prev)) == instanceID {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(idFile), 0o700); err != nil {
		return err
	}
	if err == nil { // a different instance than last time
		if rerr := os.Remove(knownHostsPath(name)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
	}
	return os.WriteFile(idFile, []byte(instanceID+"\n"), 0o600)
}

// nicknamePattern is the shape of a name that becomes a file name, an ssh Host and a word in a
// shell-run ProxyCommand. TUI-made nicknames are slugs already; the config file is hand-editable.
// A leading '-' would read as a flag; "." and ".." are directories. Leading '_' or '.' and
// doubled dots are allowed: profileSlug keeps them, and the TUI names favorites with it.
var nicknamePattern = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*$`)

func validNickname(n string) bool {
	return nicknamePattern.MatchString(n) && n != "." && n != ".."
}

// favoriteDir holds everything warren keeps for one favorite's ssh: the key and its lock,
// registrations and ownership marker, known_hosts, and the last instance id. A directory per
// favorite, so no favorite's name can collide with another's helper files.
func favoriteDir(name string) string {
	return filepath.Join(homedir.Dir(), ".ssh", "warren", name)
}

// defaultIdentityPath is where a favorite's ephemeral key is written, and so the IdentityFile its
// ~/.ssh/config block names: on disk while any connection to it is open (including
// sessions multiplexed over the first one's master).
func defaultIdentityPath(name string) string { return filepath.Join(favoriteDir(name), "id") }

// absPath expands ~ and makes p absolute. Paths written into ~/.ssh/config or passed through a
// ProxyCommand are resolved from whatever directory ssh later runs in, not this one.
func absPath(p string) string {
	p = expandHome(p)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return filepath.Join(homedir.Dir(), strings.TrimPrefix(p, "~"))
	}
	return p
}

// ---- warren ssh-config ----------------------------------------------------------------------

type sshConfigArgs struct {
	favorite string
	user     string
	key      string
	write    bool
}

func parseSSHConfigArgs(args []string) (sshConfigArgs, error) {
	var a sshConfigArgs
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--write":
			a.write = true
		case "--user", "--key":
			if i+1 >= len(args) || args[i+1] == "" {
				return a, fmt.Errorf("%s needs a value", args[i])
			}
			if args[i] == "--user" {
				a.user = args[i+1]
			} else {
				a.key = args[i+1]
			}
			i++
		default:
			if strings.HasPrefix(args[i], "-") {
				return a, fmt.Errorf("unknown flag %q", args[i])
			}
			if a.favorite != "" {
				return a, errors.New("ssh-config takes one favorite")
			}
			a.favorite = args[i]
		}
	}
	if a.favorite == "" {
		return a, errors.New("ssh-config needs a favorite, e.g. warren ssh-config my-box --write")
	}
	return a, nil
}

// sshConfigBlock is the ~/.ssh/config entry that makes `ssh <favorite>` (and scp, rsync, VS Code
// Remote-SSH) connect through warren ssh-proxy.
//
// The ProxyCommand names the user written here, never %r: ssh runs the ProxyCommand through a
// shell, and OpenSSH before 9.6 put a user from the command line (or a git URL) into %r
// unchecked (CVE-2023-51385). A different user needs its own block (ssh-config --user). IdentitiesOnly keeps ssh from offering every agent
// key before the right one, which a server's MaxAuthTries would cut short.
//
// No connection sharing, written out rather than left unset: a later `Host *` with ControlMaster
// auto would otherwise apply (ssh takes the first value per option). With ControlPersist the
// backgrounded master holds the first ssh's stderr open, and without it the first terminal can't
// return until every shared session (VS Code, scp) has closed. Each connection runs its own proxy
// and key push instead.
func sshConfigBlock(fav browser.Favorite, user, key, warrenPath, goos string) (string, error) {
	// Absolute, not ~/: ssh expands ~ from the passwd entry and warren from $HOME, and where the
	// two differ the key would be written somewhere ssh never looks.
	esc := func(p string) (string, error) { return sshkey.SSHConfigPathFor(p, goos) }
	// The user goes into a shell-run ProxyCommand: checked here too, whatever the caller did.
	if err := sshkey.CheckUser(user, "the ssh-config user"); err != nil {
		return "", err
	}
	bin, err := sshkey.SSHConfigPathFor(warrenPath, goos)
	if err != nil {
		return "", err
	}
	identity := defaultIdentityPath(fav.Nickname)
	if key != "" {
		identity = strings.TrimSuffix(absPath(key), ".pub")
	}
	idLine, err := esc(identity)
	if err != nil {
		return "", err
	}
	known, err := esc(knownHostsPath(fav.Nickname))
	if err != nil {
		return "", err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\n# Added by warren ssh-config: SSH over SSM with EC2 Instance Connect.\n")
	fmt.Fprintf(&b, "Host %s\n", fav.Nickname)
	fmt.Fprintf(&b, "  User %s\n", user)
	proxy := fmt.Sprintf(`"%s" ssh-proxy %s --user %s`, bin, fav.Nickname, user)
	if key != "" {
		k, err := sshkey.SSHConfigPathFor(absPath(key), goos)
		if err != nil {
			return "", err
		}
		proxy += fmt.Sprintf(` --key "%s"`, k)
	}
	fmt.Fprintf(&b, "  IdentityFile \"%s\"\n", idLine)
	fmt.Fprintf(&b, "  IdentitiesOnly yes\n")
	// Each session's key is new: added to the agent (AddKeysToAgent under Host * is common on
	// macOS), dead keys would pile up there and crowd out real ones on other servers.
	fmt.Fprintf(&b, "  AddKeysToAgent no\n")
	// The favorite follows a Name tag across repaves, and each rebuild has a new host key.
	// ssh-proxy empties this file when the name resolves to a new instance id, and accept-new
	// trusts the new key on first use; a changed key on the same instance is still refused.
	fmt.Fprintf(&b, "  UserKnownHostsFile \"%s\"\n", known)
	fmt.Fprintf(&b, "  StrictHostKeyChecking accept-new\n")
	fmt.Fprintf(&b, "  ControlMaster no\n")
	fmt.Fprintf(&b, "  ControlPath none\n")
	fmt.Fprintf(&b, "  ProxyCommand %s\n", proxy)
	return b.String(), nil
}

// warrenPathForSSH is the warren binary a ProxyCommand should run. The PATH entry wins over this
// process's own path because it survives upgrades (Homebrew's /opt/homebrew/bin/warren is a
// stable link into a versioned Cellar). It is absolute either way: VS Code and other GUI apps
// start ssh without the shell's PATH.
func warrenPathForSSH() string {
	self, selfErr := os.Executable()
	if p, err := exec.LookPath("warren"); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			// Only when it is this same binary: an older install first on PATH may not have
			// ssh-proxy at all, and the block would name it for good.
			if selfErr != nil || sameFile(abs, self) {
				return abs
			}
		}
	}
	if selfErr == nil {
		return self
	}
	return "warren"
}

func sameFile(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return false
	}
	ia, err1 := os.Stat(ra)
	ib, err2 := os.Stat(rb)
	return err1 == nil && err2 == nil && os.SameFile(ia, ib)
}

// hasHostBlock reports whether config already has a Host line naming host, so --write never
// adds a second, shadowed entry.
func hasHostBlock(config, host string) bool {
	for _, line := range strings.Split(config, "\n") {
		kw, args := sshConfigLine(line)
		if kw != "host" {
			continue
		}
		for _, h := range args {
			if strings.EqualFold(strings.Trim(h, `"`), host) {
				return true
			}
		}
	}
	return false
}

// sshConfigLine splits an ssh_config line into its lower-cased keyword and arguments, accepting
// both "Key value" and "Key=value".
func sshConfigLine(line string) (string, []string) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", nil
	}
	i := strings.IndexAny(line, " \t=")
	if i < 0 {
		return strings.ToLower(line), nil
	}
	rest := strings.TrimLeft(line[i:], " \t")
	rest = strings.TrimPrefix(rest, "=")
	return strings.ToLower(line[:i]), strings.Fields(rest)
}

// shadowingKeys are the options an earlier wildcard Host block would set first, and so win:
// ssh takes the first value it finds for each option.
var shadowingKeys = map[string]bool{
	"user": true, "identityfile": true, "identitiesonly": true, "proxycommand": true, "proxyjump": true,
	"controlpath": true, "controlmaster": true, "userknownhostsfile": true, "stricthostkeychecking": true,
	"addkeystoagent": true,
}

// shadowingWildcards lists the earlier wildcard Host patterns that set an option the appended
// block relies on, so --write can warn instead of silently losing to them.
func shadowingWildcards(config, nickname string) []string {
	var found []string
	// Options before the first Host line apply to every host, ahead of any block.
	inWildcard := "(options before the first Host line)"
	seen := map[string]bool{}
	for _, line := range strings.Split(config, "\n") {
		kw, args := sshConfigLine(line)
		switch {
		case kw == "host":
			inWildcard = ""
			if hostPatternsMatch(args, nickname) {
				for _, a := range args {
					if strings.ContainsAny(a, "*?") && !strings.HasPrefix(a, "!") {
						inWildcard = strings.Join(args, " ")
					}
				}
			}
		case kw == "match":
			// Only "Match all" is sure to apply; other criteria (host, user, exec…) can't be
			// judged here, and warning about every Match block teaches people to ignore it.
			inWildcard = ""
			if len(args) == 1 && strings.EqualFold(args[0], "all") {
				inWildcard = "Match all"
			}
		case inWildcard != "" && shadowingKeys[kw]:
			if !seen[inWildcard] {
				seen[inWildcard] = true
				found = append(found, inWildcard)
			}
		}
	}
	return found
}

// hostPatternsMatch is ssh_config's Host matching: some pattern matches and no negated one does.
// Patterns use * and ? only; path.Match is a superset that also accepts [], which ssh treats
// literally, close enough for a warning.
func hostPatternsMatch(patterns []string, host string) bool {
	matched := false
	for _, p := range patterns {
		p = strings.Trim(p, `"`)
		neg := strings.HasPrefix(p, "!")
		ok, _ := path.Match(strings.ToLower(strings.TrimPrefix(p, "!")), strings.ToLower(host))
		if ok && neg {
			return false
		}
		matched = matched || ok
	}
	return matched
}

// runSSHConfig is `warren ssh-config <favorite> [--write]`: print the block, or append it to
// ~/.ssh/config. Append-only, the same rule as ~/.aws/config: warren never edits or reorders
// what is already there.
func runSSHConfig(ctx context.Context, args []string) int {
	a, err := parseSSHConfigArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warren ssh-config: %v\n", err)
		return 2
	}
	fav, ok := favoriteByNickname(a.favorite)
	if !ok {
		fmt.Fprintf(os.Stderr, "warren ssh-config: %q is not a favorite — star an SSH connection on the action screen first\n", a.favorite)
		return 2
	}
	if fav.InstanceName == "" || fav.InstanceName == awsint.NoName {
		fmt.Fprintf(os.Stderr, "warren ssh-config: favorite %s names no instance; favorite an SSH connection to one\n", fav.Nickname)
		return 2
	}
	if !validNickname(fav.Nickname) {
		fmt.Fprintf(os.Stderr, "warren ssh-config: nickname %q can't be an ssh Host and file name (letters, digits, _ . -)\n", fav.Nickname)
		return 2
	}
	favUser := ""
	if fav.UsesSSHUser() { // an RDP favorite's user is a Windows login, not an OS user for ssh
		favUser = fav.SSHUser
	}
	user, source := pickSSHUser(a.user, favUser, nil)
	if source == "the default" {
		// The tag is the box's own answer; worth one lookup now, since the block's User is
		// what every connection through it uses afterwards.
		if u, err := userFromTag(ctx, fav); err == nil && u != "" {
			user, source = u, "the instance's "+sshUserTag+" tag"
		} else if lr := (loginRequiredError{}); errors.As(err, &lr) {
			fmt.Fprintf(os.Stderr, "warren ssh-config: %v\n", err) // signing in fixes it, not --user
			return 1
		} else if err != nil {
			// The block's User is what ssh passes on every connection, so a guess here would be
			// written in for good. Ask instead.
			fmt.Fprintf(os.Stderr, "warren ssh-config: couldn't read %s's %s tag (%v); pass --user to choose the OS user\n",
				fav.InstanceName, sshUserTag, err)
			return 1
		}
	}
	if err := sshkey.CheckUser(user, source); err != nil {
		fmt.Fprintf(os.Stderr, "warren ssh-config: %v\n", err)
		return 2
	}
	block, err := sshConfigBlock(fav, user, a.key, warrenPathForSSH(), runtime.GOOS)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warren ssh-config: %v\n", err)
		return 1
	}

	if !a.write {
		fmt.Print(block)
		fmt.Fprintf(os.Stderr, "\nadd it with: warren ssh-config %s --write\n", fav.Nickname)
		return 0
	}

	dir := filepath.Join(homedir.Dir(), ".ssh")
	path := filepath.Join(dir, "config")
	existing, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "warren ssh-config: %v\n", err)
		return 1
	}
	if hasHostBlock(string(existing), fav.Nickname) {
		fmt.Fprintf(os.Stderr, "warren ssh-config: %s already has a Host %s entry; left it alone\n", path, fav.Nickname)
		return 1
	}
	if hasInclude(string(existing)) {
		fmt.Fprintf(os.Stderr, "note: %s uses Include; warren did not check the included files for a Host %s entry\n", path, fav.Nickname)
	}
	for _, w := range shadowingWildcards(string(existing), fav.Nickname) {
		fmt.Fprintf(os.Stderr, "warning: the earlier \"%s\" block in %s sets options this entry needs, and ssh uses the first value "+
			"it finds (an IdentityFile there is offered before warren's key and can use up the server's MaxAuthTries); "+
			"if `ssh %s` misbehaves, move the new block above it\n", w, path, fav.Nickname)
	}
	if err := os.MkdirAll(filepath.Join(dir, "warren"), 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "warren ssh-config: %v\n", err)
		return 1
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warren ssh-config: %v\n", err)
		return 1
	}
	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		block = "\n" + block
	}
	if _, err := f.WriteString(block); err != nil {
		f.Close()
		fmt.Fprintf(os.Stderr, "warren ssh-config: %v\n", err)
		return 1
	}
	if err := f.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "warren ssh-config: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "added Host %s to %s — connect with: ssh %s\n", fav.Nickname, path, fav.Nickname)
	return 0
}

// userFromTag looks up the favorite's instance and returns its ssh-user tag ("" when untagged).
func userFromTag(ctx context.Context, fav browser.Favorite) (string, error) {
	sess, _, err := favoriteSession(ctx, fav)
	if err != nil {
		return "", err
	}
	_, tags, err := resolveInstance(ctx, sess, fav.InstanceName)
	if err != nil {
		return "", err
	}
	return tags[sshUserTag], nil
}

// isDenied reports an IAM refusal, as opposed to a transient failure worth surfacing.
func isDenied(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "UnauthorizedOperation") || strings.Contains(msg, "AccessDenied") ||
		strings.Contains(msg, "not authorized to perform")
}

func hasInclude(config string) bool {
	for _, line := range strings.Split(config, "\n") {
		if kw, _ := sshConfigLine(line); kw == "include" {
			return true
		}
	}
	return false
}
