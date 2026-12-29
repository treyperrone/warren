package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sso"
	"github.com/aws/aws-sdk-go-v2/service/ssooidc"
	ssooidctypes "github.com/aws/aws-sdk-go-v2/service/ssooidc/types"
	"github.com/aws/smithy-go"

	"github.com/treyperrone/warren/internal/awscfg"
	"github.com/treyperrone/warren/internal/browser"
	"github.com/treyperrone/warren/internal/homedir"
)

// Session holds a resolved set of AWS credentials and metadata.
type Session struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Region          string
	AccountID       string
	AccountName     string
	RoleName        string
	Label           string // display label for TUI
	// ProfileName is set only for sessions resolved from a named [profile] block, so a
	// consumer can name the profile instead of passing keys. Empty for SSO sessions.
	ProfileName string
	// Expires is when the credentials stop working, zero if not known — a profile backed by
	// long-lived IAM keys has no expiry to report.
	Expires time.Time
}

// SSOSessionConfig is a parsed [sso-session] block from ~/.aws/config.
type SSOSessionConfig struct {
	Name     string
	StartURL string
	Region   string
	// Scopes is sso_registration_scopes. Registering the OIDC client WITH scopes is
	// what makes AWS issue a refresh token, so this is required for silent renewal —
	// a scopeless registration only ever gets an access token.
	Scopes []string
}

// defaultScopes is what the AWS CLI uses when sso_registration_scopes is absent.
var defaultScopes = []string{"sso:account:access"}

func (s SSOSessionConfig) scopes() []string {
	if len(s.Scopes) == 0 {
		return defaultScopes
	}
	return s.Scopes
}

// ProfileConfig is a named [profile] block, carrying the keys that decide how — and whether
// — a sign-in can satisfy it.
type ProfileConfig struct {
	Name string
	// SSOSession is the sso_session key: the modern format, pointing at an [sso-session]
	// block. Signing in to that block is what makes this profile work.
	SSOSession string
	// SSOStartURL/SSORegion are the legacy inline format (sso_start_url in the profile
	// itself, no sso-session block). It predates refresh tokens but authenticates through
	// the same device flow, so login can serve it by synthesizing a session config.
	SSOStartURL string
	SSORegion   string
	// CredsSession is the --session name embedded in a `credential_process = warren creds
	// ...` command line (AddCredentialProcessProfile's own format), when this profile is one
	// of warren's own. Deliberately separate from SSOSession: LoginSession gates the
	// interactive device-auth flow on SSOSession being set, and a credential_process profile
	// is correctly excluded from that (warren creds handles its own auth). CredsSession
	// exists only so ProfilesForSession can still find these profiles for cascade removal —
	// the profile type `warren setup`/favorites actually create day to day.
	CredsSession string
}

// LoginSession resolves the sso-session a sign-in for this profile should run against, or
// false for a profile nothing device-auth can help — static keys, assume-role from keys, a
// credential process. Those aren't errors; they are profiles whose credentials either work
// or need fixing in ~/.aws/config, and the caller says which by resolving them.
func (p ProfileConfig) LoginSession(sessions []SSOSessionConfig) (*SSOSessionConfig, bool) {
	if p.SSOSession != "" {
		for i := range sessions {
			if sessions[i].Name == p.SSOSession {
				return &sessions[i], true
			}
		}
		// Named a block that does not exist: surface it as an SSO profile with no target
		// rather than "nothing to do" — the config is broken, not keys-based.
		return nil, true
	}
	if p.SSOStartURL != "" {
		// Legacy format: the profile is its own session, minus the name. Scopes stay
		// default; if the Identity Center instance rejects scoped registration, Login
		// already falls back to a scopeless one.
		return &SSOSessionConfig{Name: p.Name, StartURL: p.SSOStartURL, Region: p.SSORegion}, true
	}
	return nil, false
}

// Account is an SSO-enumerated account.
type Account struct {
	ID   string
	Name string
}

// ConfigPath is the shared AWS config file. It belongs to the `aws` CLI, Terraform, and
// every SDK on the machine — this package reads it freely but only ever appends to it.
func ConfigPath() string {
	// AWS_CONFIG_FILE is the documented override and the aws CLI honours it, so ignoring it meant
	// warren read a different file from the CLI on any machine that set it — while sharing the
	// same SSO token cache, which is a confusing way to fail.
	//
	// Except warren's own sentinel: `warren shell`/`exec` set this exact value on a child so that
	// child's AWS calls cannot see an ambient [default] profile. Running warren again from inside
	// that child — its ordinary, expected shell — inherits the same environment, and honouring
	// the sentinel here would make warren unable to find its own sso-sessions, showing first-run
	// setup on a machine that is already configured. A value the user set deliberately for their
	// own reasons is still honoured; only this one specific, warren-generated value is skipped.
	if p := os.Getenv("AWS_CONFIG_FILE"); p != "" {
		if sentinel, _ := NeutralizedProfilePaths(); p != sentinel {
			return p
		}
	}
	return filepath.Join(homedir.Dir(), ".aws", "config")
}

// ParseConfig reads ~/.aws/config and returns all sso-session blocks and named profiles.
//
// A missing file is not an error: it is the ordinary state of a machine that has never run
// `aws configure`, and the caller offers to create one. An unreadable file still is — that
// means a permissions or I/O problem the user needs told about, not an empty config.
func ParseConfig() ([]SSOSessionConfig, []ProfileConfig, error) {
	data, err := os.ReadFile(ConfigPath())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("reading ~/.aws/config: %w", err)
	}

	var sessions []SSOSessionConfig
	var profiles []ProfileConfig
	var cur map[string]string
	var curHeader string

	flush := func() {
		if cur == nil {
			return
		}
		switch {
		case strings.HasPrefix(curHeader, "sso-session "):
			// TrimSpace, not just TrimPrefix: the line-level trim above only strips outside
			// the brackets, so a hand-edited "[sso-session foo ]" would otherwise name a
			// session literally called "foo " — invisible, and unreachable by anything that
			// later matches on this name (a profile's sso_session, or AddSSOSession's
			// duplicate check), with no error surfaced anywhere.
			name := strings.TrimSpace(strings.TrimPrefix(curHeader, "sso-session "))
			var scopes []string
			for _, s := range strings.Split(cur["sso_registration_scopes"], ",") {
				if s = strings.TrimSpace(s); s != "" {
					scopes = append(scopes, s)
				}
			}
			sessions = append(sessions, SSOSessionConfig{
				Name:     name,
				StartURL: cur["sso_start_url"],
				Region:   cur["sso_region"],
				Scopes:   scopes,
			})
		case strings.HasPrefix(curHeader, "profile "):
			name := strings.TrimSpace(strings.TrimPrefix(curHeader, "profile ")) // same trailing-space gap as sso-session, above
			if name != "default" {
				profiles = append(profiles, ProfileConfig{
					Name:         name,
					SSOSession:   cur["sso_session"],
					SSOStartURL:  cur["sso_start_url"],
					SSORegion:    cur["sso_region"],
					CredsSession: credsProcessSession(cur["credential_process"]),
				})
			}
		}
	}

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flush()
			curHeader = line[1 : len(line)-1]
			cur = map[string]string{}
			continue
		}
		if cur != nil && strings.Contains(line, "=") {
			parts := strings.SplitN(line, "=", 2)
			cur[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
		}
	}
	flush()
	return sessions, profiles, nil
}

// credsProcessSession extracts the --session value from a credential_process line in
// AddCredentialProcessProfile's own format ("warren creds --session X --account Y --role
// Z"). validSessionName already forbids spaces and shell metacharacters in a session name at
// write time, so splitting on whitespace is exact for anything warren itself wrote; anything
// else (a hand-written credential_process, a different tool's) yields "", same as absent.
func credsProcessSession(cmdline string) string {
	fields := strings.Fields(cmdline)
	for i, f := range fields {
		if f == "--session" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

// validSessionName reports whether name is safe to write inside an [sso-session <name>] header.
func validSessionName(name string) bool {
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// ValidateSSOSession checks a proposed sso-session block before it is written. The cost of
// a typo here is a confusing OIDC failure several screens later, so it is worth catching
// the obvious cases at the point of entry.
func ValidateSSOSession(s SSOSessionConfig) error {
	switch {
	case s.Name == "":
		return errors.New("name is required")
	// The name becomes the text inside [sso-session <name>], so anything that would break the
	// header has to be rejected rather than escaped. This is an allowlist because the previous
	// blocklist — " \t[]" — read as "whitespace or a bracket" but let \n, \r, \v and \f
	// through, and a newline splits the header across two lines. ~/.aws/config is shared with
	// the aws CLI, Terraform and every SDK on the machine, so corrupting it breaks all of them,
	// which is the same reason this file is only ever appended to.
	case !validSessionName(s.Name):
		return errors.New("name can contain only letters, digits, dots, dashes and underscores")
	case s.StartURL == "":
		return errors.New("start URL is required")
	case s.Region == "":
		return errors.New("region is required")
	}

	u, err := url.Parse(s.StartURL)
	if err != nil {
		return fmt.Errorf("start URL is not a URL: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return errors.New("start URL must be a full https:// URL, e.g. https://my-org.awsapps.com/start")
	}
	return nil
}

// AddSSOSession appends an [sso-session] block to ~/.aws/config.
//
// It appends rather than rewriting, deliberately. ParseConfig is lossy — it discards
// comments, ordering, and every key it does not model — so serialising its output back to
// disk would silently destroy config belonging to the AWS CLI, Terraform, and every SDK
// that shares this file. Appending touches nothing that is already there, and a backup is
// taken first so even a botched append is recoverable.
func AddSSOSession(s SSOSessionConfig) error {
	if err := ValidateSSOSession(s); err != nil {
		return err
	}

	existing, _, err := ParseConfig()
	if err != nil {
		return err
	}
	for _, e := range existing {
		if e.Name == s.Name {
			return fmt.Errorf("an sso-session named %q already exists in ~/.aws/config", s.Name)
		}
	}

	path := ConfigPath()
	scopes := strings.Join(s.scopes(), ",")
	block := fmt.Sprintf("\n# added by warren\n[sso-session %s]\nsso_start_url = %s\nsso_region = %s\nsso_registration_scopes = %s\n",
		s.Name, s.StartURL, s.Region, scopes)
	return appendConfigBlock(path, block)
}

// AddCredentialProcessProfile appends a [profile] block whose credentials come from
// `warren creds`: the SDK-standard credential_process hook, which makes every SDK and the
// aws CLI call warren on demand and therefore never hold stale credentials. This is the
// answer to "keep it alive for tools warren did not launch" that needs no daemon and writes
// no keys to disk — the process IS the refresh.
//
// Append-only with a backup, exactly like AddSSOSession and for the same reason: this file
// belongs to every AWS tool on the machine.
func AddCredentialProcessProfile(name, sessionName, accountID, role string) error {
	switch {
	case name == "":
		return errors.New("profile name is required")
	// The name lands inside [profile <name>] and the rest inside a command line, so both
	// reuse the sso-session allowlist rather than inventing escaping rules for a shared file.
	case name == "default":
		// [profile default] is not how default works (the CLI reads a bare [default]
		// section), and ParseConfig deliberately drops the name — so this would append a
		// block warren could then neither list nor remove.
		return errors.New("\"default\" cannot be a warren-managed profile name")
	case !validSessionName(name):
		return errors.New("profile name can contain only letters, digits, dots, dashes and underscores")
	// validSessionName vacuously accepts "" — it validates characters, not presence — so
	// emptiness is its own check, or a malformed credential_process line reaches the file.
	case sessionName == "", accountID == "", role == "":
		return errors.New("session, account and role are all required")
	case !validSessionName(sessionName), !validSessionName(accountID), !validSessionName(role):
		return errors.New("session, account and role must not contain spaces or shell metacharacters")
	}

	sessions, profiles, err := ParseConfig()
	if err != nil {
		return err
	}
	for _, p := range profiles {
		if p.Name == name {
			return fmt.Errorf("a profile named %q already exists in ~/.aws/config", name)
		}
	}
	found := false
	for _, sess := range sessions {
		if sess.Name == sessionName {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("no sso-session named %q in ~/.aws/config", sessionName)
	}

	// "warren" bare, resolved through PATH like any credential_process line a person would
	// write — an absolute path would break on the next Homebrew upgrade or RC swap.
	block := fmt.Sprintf("\n# added by warren\n[profile %s]\ncredential_process = warren creds --session %s --account %s --role %s\n",
		name, sessionName, accountID, role)
	return appendConfigBlock(ConfigPath(), block)
}

// ProfileBlockText returns the exact lines a removal would delete — the [profile name]
// header through the last line before the next section — so a confirm screen can show the
// user precisely what is about to leave the file, not a summary of it.
func ProfileBlockText(name string) (string, error) {
	return blockText(ConfigPath(), "[profile "+name+"]", "profile "+name)
}

// SSOSessionBlockText is ProfileBlockText's counterpart for an [sso-session name] block.
func SSOSessionBlockText(name string) (string, error) {
	return blockText(ConfigPath(), "[sso-session "+name+"]", "sso-session "+name)
}

func blockText(path, header, describe string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading ~/.aws/config: %w", err)
	}
	_, removed := splitBlock(string(data), header)
	if removed == "" {
		return "", fmt.Errorf("no [%s] block in ~/.aws/config", describe)
	}
	return removed, nil
}

// RemoveProfileBlock deletes every [profile name] section from ~/.aws/config.
//
// This is one of two deliberate exceptions to "warren only ever appends to this file", and
// it keeps the spirit of the rule by being textual surgery, not a parse-and-rewrite: every
// byte outside the removed section — comments, ordering, keys warren has never heard of —
// survives verbatim, because ParseConfig is lossy and round-tripping through it is exactly
// the failure mode the append-only rule exists to prevent. A .warren.bak copy is taken
// first, same as every other touch of this file.
func RemoveProfileBlock(name string) error {
	return removeBlock(ConfigPath(), "[profile "+name+"]", "profile "+name)
}

// RemoveSSOSessionBlock is RemoveProfileBlock's counterpart for an [sso-session name]
// block — the other deliberate exception to append-only.
func RemoveSSOSessionBlock(name string) error {
	return removeBlock(ConfigPath(), "[sso-session "+name+"]", "sso-session "+name)
}

func removeBlock(path, header, describe string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading ~/.aws/config: %w", err)
	}
	kept, removed := splitBlock(string(data), header)
	if removed == "" {
		return fmt.Errorf("no [%s] block in ~/.aws/config", describe)
	}

	if err := os.WriteFile(path+".warren.bak", data, 0o600); err != nil {
		return fmt.Errorf("backing up ~/.aws/config: %w", err)
	}
	if err := os.WriteFile(path, []byte(kept), 0o600); err != nil {
		return fmt.Errorf("writing ~/.aws/config: %w", err)
	}
	return nil
}

// RemoveSSOSessionCascade removes an [sso-session] block and every named [profile] block from
// ~/.aws/config in one write, backed up once, before any of it is touched.
//
// Doing this as repeated RemoveProfileBlock/RemoveSSOSessionBlock calls would work — each is
// its own safe surgical delete — but each also takes its OWN backup first, so the last call
// in the sequence overwrites .warren.bak with the state right before *it* ran. By the time a
// multi-step cascade finishes, recovery only reaches the final step: the profiles removed by
// earlier calls are gone from the backup too, not just the live file. One backup, one write.
func RemoveSSOSessionCascade(sessionName string, profileNames []string) error {
	path := ConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading ~/.aws/config: %w", err)
	}
	text := string(data)
	for _, name := range profileNames {
		kept, removed := splitBlock(text, "[profile "+name+"]")
		if removed == "" {
			return fmt.Errorf("no [profile %s] block in ~/.aws/config", name)
		}
		text = kept
	}
	kept, removed := splitBlock(text, "[sso-session "+sessionName+"]")
	if removed == "" {
		return fmt.Errorf("no [sso-session %s] block in ~/.aws/config", sessionName)
	}
	text = kept

	if err := os.WriteFile(path+".warren.bak", data, 0o600); err != nil {
		return fmt.Errorf("backing up ~/.aws/config: %w", err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return fmt.Errorf("writing ~/.aws/config: %w", err)
	}
	return nil
}

// ProfilesForSession returns the subset of profiles that sign in via the named sso-session —
// the profiles a session removal would orphan, and so the ones that should be removed
// alongside it.
func ProfilesForSession(profiles []ProfileConfig, sessionName string) []ProfileConfig {
	var out []ProfileConfig
	for _, p := range profiles {
		if p.SSOSession == sessionName || p.CredsSession == sessionName {
			out = append(out, p)
		}
	}
	return out
}

// splitBlock partitions the file into what stays and what goes for one "[header]" section.
// A section runs from its header to the line before the next [header]. A "# added by
// warren" comment sitting directly above the header goes with its block — it describes
// nothing else — while every other comment stays, because ownership of those is unknowable.
func splitBlock(text, header string) (kept, removed string) {
	lines := strings.SplitAfter(text, "\n")
	var keep, gone []string
	removing := false
	const warrenComment = "# added by warren"
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			// A warren comment sitting at a section boundary belongs to the section BELOW
			// it, on both sides of the cut: pulled out of keep when its block is about to
			// be removed, and handed back from gone when the removed section ends and the
			// next (kept) block's comment would otherwise vanish with it.
			if !removing && trimmed == header &&
				len(keep) > 0 && strings.TrimSpace(keep[len(keep)-1]) == warrenComment {
				gone = append(gone, keep[len(keep)-1])
				keep = keep[:len(keep)-1]
			}
			if removing && trimmed != header &&
				len(gone) > 0 && strings.TrimSpace(gone[len(gone)-1]) == warrenComment {
				keep = append(keep, gone[len(gone)-1])
				gone = gone[:len(gone)-1]
			}
			removing = trimmed == header
		}
		if removing {
			gone = append(gone, line)
			continue
		}
		keep = append(keep, line)
	}
	return strings.Join(keep, ""), strings.Join(gone, "")
}

// appendConfigBlock backs up whatever exists, then strictly appends. Together with
// removeBlock's surgical delete (RemoveProfileBlock, RemoveSSOSessionBlock), these are the
// only writers of ~/.aws/config.
func appendConfigBlock(path, block string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating ~/.aws: %w", err)
	}

	// Back up whatever is already there before touching it. A missing file needs no backup.
	//
	// #nosec G703,G304 -- gosec sees a non-literal path and reports traversal. path is
	// ConfigPath(): the user's own home directory, or AWS_CONFIG_FILE if they set it. No caller
	// supplies it and no request data reaches it. A user able to set their own environment can
	// already read and write their own files.
	if prev, err := os.ReadFile(path); err == nil {
		if err := os.WriteFile(path+".warren.bak", prev, 0o600); err != nil {
			return fmt.Errorf("backing up ~/.aws/config: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reading ~/.aws/config: %w", err)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening ~/.aws/config: %w", err)
	}
	// One close, always reached, and its error always checked — rather than `defer f.Close()` or a
	// bare Close on the error path. For a file opened for writing, Close is where buffered data
	// actually reaches the disk, so discarding its error can report a successful append that never
	// landed, on a full disk or a network filesystem. Reporting success for a block that is not in
	// the file is the one outcome this function is built to avoid.
	//
	// The write error takes precedence when both fail: it says what went wrong, where a close
	// error on an already-failed write is a consequence rather than the cause.
	_, writeErr := f.WriteString(block)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("writing ~/.aws/config: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("writing ~/.aws/config: %w", closeErr)
	}
	return nil
}

// tokenRecord mirrors the AWS CLI v2 SSO token cache schema field-for-field. Reading it
// means `aws sso login` already satisfies us; writing the same shape keeps the refresh
// material (client registration + refresh token) alongside the access token, which is the
// whole reason silent renewal is possible.
type tokenRecord struct {
	StartURL              string `json:"startUrl"`
	Region                string `json:"region,omitempty"`
	AccessToken           string `json:"accessToken"`
	ExpiresAt             string `json:"expiresAt"`
	RefreshToken          string `json:"refreshToken,omitempty"`
	ClientID              string `json:"clientId,omitempty"`
	ClientSecret          string `json:"clientSecret,omitempty"`
	RegistrationExpiresAt string `json:"registrationExpiresAt,omitempty"`
}

// expirySkew treats a token as dead slightly early, so we never hand out a token that
// expires mid-request.
const expirySkew = 60 * time.Second

func ssoCacheDir() string {
	return filepath.Join(homedir.Dir(), ".aws", "sso", "cache")
}

// live reports whether an RFC3339 timestamp is still in the future. An unparseable or
// absent timestamp counts as dead: we would rather re-auth than use a token we can't date.
func live(ts string) bool {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return false
	}
	return time.Now().Add(expirySkew).Before(t)
}

// canRefresh reports whether a record carries everything CreateToken needs for the
// refresh_token grant. The client registration expires independently of the token, and a
// refresh against a dead registration just fails.
func (r *tokenRecord) canRefresh() bool {
	return r != nil && r.RefreshToken != "" && r.ClientID != "" && r.ClientSecret != "" &&
		live(r.RegistrationExpiresAt)
}

// readFileRetrying is os.ReadFile with a few retries — the read-side counterpart to
// renameReplacingExisting's write-side retries. A concurrent writeRecord replacing this exact
// file (another warren process, or the AWS CLI) can leave a brief window on Windows where the
// file is momentarily gone or locked mid-swap; without a retry, that single unlucky poll reads
// as "nothing cached" — the same wrong conclusion a truncated read would produce, and the
// reason writeRecord writes atomically in the first place.
func readFileRetrying(path string) ([]byte, error) {
	const attempts = 40
	var lastErr error
	for i := 0; i < attempts; i++ {
		data, err := os.ReadFile(path)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if i < attempts-1 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	return nil, lastErr
}

// cachedRecord returns the best cached record for a start URL: a live access token if one
// exists, otherwise a refreshable record. Unlike a plain expiry filter, an expired record
// is still worth returning — its refresh token is what saves us a browser round trip.
func cachedRecord(startURL string) *tokenRecord {
	entries, err := os.ReadDir(ssoCacheDir())
	if err != nil {
		return nil
	}
	var refreshable *tokenRecord
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := readFileRetrying(filepath.Join(ssoCacheDir(), e.Name()))
		if err != nil {
			continue
		}
		var rec tokenRecord
		if json.Unmarshal(data, &rec) != nil || rec.StartURL != startURL {
			continue
		}
		if rec.AccessToken != "" && live(rec.ExpiresAt) {
			return &rec // best case, stop looking
		}
		if refreshable == nil && rec.canRefresh() {
			r := rec
			refreshable = &r
		}
	}
	return refreshable
}

// PendingLogin is a device authorization that has been started but not yet approved: the
// verification URL and user code exist, and AWS is waiting for a human to say yes.
//
// It is a separate step from waiting so a UI can put the URL and code *on screen* before the
// blocking poll starts. The old single-call Login printed them to stderr, which the TUI's alt
// screen made invisible — the flow only ever worked because the auto-opened browser carried
// the code in its URL, and any user whose browser failed to open was stuck staring at a
// spinner with no way to know what to type where.
type PendingLogin struct {
	// VerificationURL is the full URL with the user code embedded; opening it leaves only
	// an Allow click. UserCode is shown separately for the no-browser path, where the URL
	// is retyped on another device and the code entered by hand.
	VerificationURL string
	UserCode        string
	// TokenExpiresAt and AutoRenews are set by Wait once the token is granted: when the
	// access token dies, and whether a refresh token means warren renews it silently. The
	// Identity Center SESSION ceiling — the org-set duration after which even refresh stops
	// working — is deliberately not a field, because AWS discloses it through no grant
	// response and no non-admin API; it is only ever discovered by a refresh failing.
	TokenExpiresAt time.Time
	AutoRenews     bool
	// RegistrationWarning is set when the scoped client registration failed and the bare
	// retry succeeded: sign-in works but silent renewal will not. It is a field, not a
	// stderr print, because StartLogin's primary caller runs behind the TUI's alt screen,
	// where stderr is exactly the channel this type exists to stop relying on.
	RegistrationWarning string

	sess     SSOSessionConfig
	oidc     *ssooidc.Client
	reg      *ssooidc.RegisterClientOutput
	device   *ssooidc.StartDeviceAuthorizationOutput
	interval time.Duration
	deadline time.Time
}

// StartLogin registers the OIDC client and starts a device authorization, returning the
// pending login for the caller to surface and then Wait on.
func StartLogin(ctx context.Context, sess SSOSessionConfig) (*PendingLogin, error) {
	cfg, err := awscfg.Load(ctx, config.WithRegion(sess.Region))
	if err != nil {
		return nil, err
	}
	oidc := ssooidc.NewFromConfig(cfg)

	// Scopes are load-bearing: AWS only returns a refresh token from CreateToken if the
	// client was registered with them. Without this the tool re-runs the browser flow on
	// every expiry, which is what it used to do.
	//
	// Scopeless registration is the fallback, not the goal. If an Identity Center instance
	// rejects the scoped registration, losing silent renewal beats being unable to log in
	// at all — so warn and retry bare rather than failing outright.
	reg, err := oidc.RegisterClient(ctx, &ssooidc.RegisterClientInput{
		ClientName: aws.String("warren"),
		ClientType: aws.String("public"),
		Scopes:     sess.scopes(),
	})
	var regWarning string
	if err != nil {
		regWarning = fmt.Sprintf("scoped registration failed (%v); continuing without scopes — sessions will not auto-renew", err)
		reg, err = oidc.RegisterClient(ctx, &ssooidc.RegisterClientInput{
			ClientName: aws.String("warren"),
			ClientType: aws.String("public"),
		})
	}
	if err != nil {
		return nil, fmt.Errorf("register client: %w", err)
	}

	auth, err := oidc.StartDeviceAuthorization(ctx, &ssooidc.StartDeviceAuthorizationInput{
		ClientId:     reg.ClientId,
		ClientSecret: reg.ClientSecret,
		StartUrl:     aws.String(sess.StartURL),
	})
	if err != nil {
		return nil, fmt.Errorf("start device auth: %w", err)
	}

	interval := time.Duration(auth.Interval) * time.Second
	if interval == 0 {
		interval = 5 * time.Second
	}
	return &PendingLogin{
		VerificationURL:     aws.ToString(auth.VerificationUriComplete),
		UserCode:            aws.ToString(auth.UserCode),
		RegistrationWarning: regWarning,
		sess:                sess,
		oidc:                oidc,
		reg:                 reg,
		device:              auth,
		interval:            interval,
		deadline:            time.Now().Add(time.Duration(auth.ExpiresIn) * time.Second),
	}, nil
}

// Wait polls until the user approves the authorization, the code expires, or ctx is
// cancelled, and returns the access token. Cancellation is checked on every sleep — the old
// loop used bare time.Sleep, so quitting the TUI mid-login left the process alive for up to
// one full poll interval after its screen was gone.
func (p *PendingLogin) Wait(ctx context.Context) (string, error) {
	timer := time.NewTimer(p.interval)
	defer timer.Stop()

	for time.Now().Before(p.deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
		}
		timer.Reset(p.interval)

		tok, err := p.oidc.CreateToken(ctx, &ssooidc.CreateTokenInput{
			ClientId:     p.reg.ClientId,
			ClientSecret: p.reg.ClientSecret,
			GrantType:    aws.String("urn:ietf:params:oauth:grant-type:device_code"),
			DeviceCode:   p.device.DeviceCode,
		})
		if err != nil {
			if strings.Contains(err.Error(), "AuthorizationPendingException") ||
				strings.Contains(err.Error(), "SlowDownException") {
				continue
			}
			return "", fmt.Errorf("create token: %w", err)
		}
		// Persist the refresh material, not just the access token — that is what lets the
		// next run renew silently instead of reopening the browser.
		p.TokenExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
		p.AutoRenews = aws.ToString(tok.RefreshToken) != ""
		// Observation, not function: the sign-in moment is half of learning the org's
		// session ceiling (the end is the other half, recorded when renewal stops working),
		// so a failure to write it costs a nicety, never the login.
		_ = browser.RecordSignIn(p.sess.StartURL, time.Now())
		writeRecord(&tokenRecord{
			StartURL:              p.sess.StartURL,
			Region:                p.sess.Region,
			AccessToken:           aws.ToString(tok.AccessToken),
			ExpiresAt:             expiryStamp(int(tok.ExpiresIn)),
			RefreshToken:          aws.ToString(tok.RefreshToken),
			ClientID:              aws.ToString(p.reg.ClientId),
			ClientSecret:          aws.ToString(p.reg.ClientSecret),
			RegistrationExpiresAt: time.Unix(p.reg.ClientSecretExpiresAt, 0).UTC().Format(time.RFC3339),
		})
		return aws.ToString(tok.AccessToken), nil
	}
	return "", fmt.Errorf("login timed out")
}

// Login performs the SSO device-auth flow and returns a live access token: StartLogin, the
// URL and code on stderr, the preferred browser, then Wait. This is the whole flow for a
// plain terminal; the TUI drives the same pieces itself so the code lands on its alt screen
// instead of behind it.
func Login(ctx context.Context, sess SSOSessionConfig) (string, error) {
	pending, err := StartLogin(ctx, sess)
	if err != nil {
		return "", err
	}

	fmt.Fprintf(os.Stderr, "\n[sso] Signing in to %s\n", sess.StartURL)
	if pending.RegistrationWarning != "" {
		fmt.Fprintf(os.Stderr, "[sso] %s\n", pending.RegistrationWarning)
	}
	fmt.Fprintf(os.Stderr, "[sso] If no browser opens, visit: %s\n", pending.VerificationURL)
	fmt.Fprintf(os.Stderr, "[sso] User code: %s\n", pending.UserCode)
	// The per-session override applies here too: `warren login work` from a terminal should
	// land in the same browser profile the TUI would use for that session.
	pref, _ := browser.ResolvePrefFor(sess.StartURL)
	fmt.Fprintf(os.Stderr, "[sso] %s\n\n", browser.OpenForLogin(pref, pending.VerificationURL))

	return pending.Wait(ctx)
}

func expiryStamp(expiresIn int) string {
	return time.Now().Add(time.Duration(expiresIn) * time.Second).UTC().Format(time.RFC3339)
}

// refresh exchanges a refresh token for a new access token — no browser, no user action.
func refresh(ctx context.Context, sess SSOSessionConfig, rec *tokenRecord) (string, error) {
	cfg, err := awscfg.Load(ctx, config.WithRegion(sess.Region))
	if err != nil {
		return "", err
	}
	out, err := ssooidc.NewFromConfig(cfg).CreateToken(ctx, &ssooidc.CreateTokenInput{
		ClientId:     aws.String(rec.ClientID),
		ClientSecret: aws.String(rec.ClientSecret),
		GrantType:    aws.String("refresh_token"),
		RefreshToken: aws.String(rec.RefreshToken),
	})
	if err != nil {
		return "", fmt.Errorf("refresh token: %w", err)
	}

	next := *rec
	next.AccessToken = aws.ToString(out.AccessToken)
	next.ExpiresAt = expiryStamp(int(out.ExpiresIn))
	// AWS may rotate the refresh token; if it doesn't, the old one stays valid.
	if rt := aws.ToString(out.RefreshToken); rt != "" {
		next.RefreshToken = rt
	}
	writeRecord(&next)
	return next.AccessToken, nil
}

// writeRecord stores a token record under our own filename.
//
// We deliberately never overwrite a cache file the AWS CLI wrote. The CLI derives its
// filename itself and owns that file's full schema; clobbering it risks dropping a field we
// don't model. The cost is that after we refresh a CLI-issued token, the CLI's copy still
// holds the pre-rotation refresh token — if AWS rotated it, the CLI falls back to a normal
// `aws sso login`. Losing a silent renewal on the CLI side beats corrupting its cache.
func writeRecord(rec *tokenRecord) {
	dir := ssoCacheDir()
	_ = os.MkdirAll(dir, 0700)
	// #nosec G117 -- gosec flags the marshalled AccessToken as a secret reaching disk, which it
	// is. This is ~/.aws/sso/cache, whose format and location AWS defines; the aws CLI writes
	// the same token to the same place. Writing it is the point — it is what makes silent
	// renewal possible instead of a browser prompt every hour. Written 0600 into a 0700 dir.
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	// hash of the start URL as filename, mirroring the AWS CLI convention
	name := fmt.Sprintf("warren-%x.json", hashString(rec.StartURL))
	// Temp file + rename, not a direct WriteFile: two warren processes can both be refreshing
	// this start URL near expiry (see the re-read in SilentToken below), and a concurrent
	// reader must never observe a half-written file — a truncated read here silently reads as
	// "nothing cached" (cachedRecord's json.Unmarshal failure), which is only self-healing if
	// nobody needed that token in the same instant.
	tmp, err := os.CreateTemp(dir, "warren-*.json.tmp")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name()) // no-op once the rename below succeeds
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return
	}
	if tmp.Close() != nil {
		return
	}
	renameReplacingExisting(tmp.Name(), filepath.Join(dir, name))
}

// renameReplacingExisting is os.Rename with a few retries: POSIX rename onto an existing
// destination is a single atomic swap, but Windows's MoveFileEx has to delete-then-create
// under the hood, which a concurrent reader (this cache file has several: the AWS CLI, and
// under load a second warren process refreshing the same start URL — see the re-read in
// SilentToken) or antivirus scanning it can transiently contend with, failing the rename
// outright rather than just racing a reader for which state it sees. A silently-dropped
// rename is worse than a delayed one: the write is lost outright rather than merely late, so
// this is worth a few retries where a plain os.WriteFile never needed any.
func renameReplacingExisting(oldpath, newpath string) {
	const attempts = 40
	for i := 0; i < attempts; i++ {
		if os.Rename(oldpath, newpath) == nil {
			return
		}
		if i < attempts-1 {
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func hashString(s string) uint32 {
	var h uint32 = 2166136261
	for _, c := range []byte(s) {
		h ^= uint32(c)
		h *= 16777619
	}
	return h
}

// TokenInfo reports the cached access token's expiry for a start URL and whether a silent
// renewal will follow it, without any network call. ok is false when nothing usable is
// cached. This is the most anyone can display about session lifetime: the org's Identity
// Center session ceiling is not disclosed by any non-admin API, so "renews silently until
// the org session ends" is as precise as AWS allows.
func TokenInfo(startURL string) (expiresAt time.Time, renews, ok bool) {
	rec := cachedRecord(startURL)
	if rec == nil || rec.AccessToken == "" {
		return time.Time{}, false, false
	}
	t, err := time.Parse(time.RFC3339, rec.ExpiresAt)
	if err != nil {
		return time.Time{}, false, false
	}
	return t, rec.canRefresh(), true
}

// ErrLoginRequired means the session cannot be renewed without the user completing the
// device-auth flow. It exists so a caller that must not block — anything running in the
// background — can tell "needs a browser" apart from a real failure and say so instead.
var ErrLoginRequired = errors.New("SSO login required")

// SilentToken returns a usable access token without ever starting the device-auth flow,
// returning ErrLoginRequired when that is the only remaining option.
//
//  1. a cached token that is unexpired AND still accepted by the SSO API
//  2. a silent refresh_token exchange — no browser
//
// Step 1 revalidates rather than trusting the clock alone: a token can be revoked
// server-side (logout elsewhere, session policy change) while its expiry still looks fine.
func SilentToken(ctx context.Context, sess SSOSessionConfig) (string, error) {
	rec := cachedRecord(sess.StartURL)

	if rec != nil && rec.AccessToken != "" && live(rec.ExpiresAt) {
		if err := validate(ctx, sess, rec.AccessToken); err == nil {
			return rec.AccessToken, nil
		}
	}

	if rec.canRefresh() {
		token, err := refresh(ctx, sess, rec)
		if err == nil {
			return token, nil
		}
		// Refresh failed. Only an AUTH rejection is the org's session ceiling — the one
		// observable signal worth learning a session duration from. A network blip, DNS
		// failure, or throttle also fails a refresh, and learning "your org session lasts
		// 40 minutes" from a dropped wifi packet poisons every later hard-expires estimate.
		if isSessionEnded(err) {
			// Before believing the session actually ended: a refresh token AWS accepts is
			// single-use and warren isn't the only reader of this cache file — the CLI and a
			// second warren process on the same box both read and refresh from it too. If one
			// of them won this exact race, it already rotated the refresh token and wrote a
			// fresh access token here; ours failing with the same InvalidGrantException a truly
			// dead session produces is then a benign collision, not an ended session.
			if token, raced := awaitRefreshRace(ctx, sess.StartURL, rec.AccessToken); raced {
				return token, nil
			}
			_ = browser.RecordSessionEnd(sess.StartURL, time.Now())
		}
	}

	return "", ErrLoginRequired
}

// staleRefreshRace settles, without any lock, whether a refresh that just failed with an
// AUTH rejection actually means the session ended, or only means someone else — the AWS CLI,
// or a second warren process on the same box — already refreshed this exact start URL first
// and rotated the single-use refresh token out from under this call. A live re-read tells the
// two apart: if the cache now holds a different, still-live access token, that refresh
// succeeded and the session is obviously not dead, so its token is used instead of failing.
func staleRefreshRace(startURL, priorAccessToken string) (freshToken string, raced bool) {
	fresh := cachedRecord(startURL)
	if fresh != nil && fresh.AccessToken != "" && fresh.AccessToken != priorAccessToken && live(fresh.ExpiresAt) {
		return fresh.AccessToken, true
	}
	return "", false
}

// refreshRaceWait is how long a rejected refresh waits for a winner to show up in the cache.
var refreshRaceWait = 2 * time.Second

// awaitRefreshRace is staleRefreshRace, repeated for a moment. Connections that start together
// (VS Code, parallel scp: each is its own `warren ssh-proxy`) spend the same refresh token within
// milliseconds, so a loser can be rejected before the winner has written its new token. A session
// that did end only costs this wait before the sign-in it needs anyway.
func awaitRefreshRace(ctx context.Context, startURL, priorAccessToken string) (string, bool) {
	deadline := time.Now().Add(refreshRaceWait)
	for {
		if token, raced := staleRefreshRace(startURL, priorAccessToken); raced {
			return token, true
		}
		if !time.Now().Before(deadline) {
			return "", false
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// LiveToken returns a usable access token, escalating as far as it must — including the full
// device-auth login, which prints a user code and opens a browser.
//
// Only call this where blocking on the user is acceptable. A background refresh must use
// SilentToken: device auth polls for as long as the code is valid, and from a background task
// inside the TUI that means the prompt is painted behind the alt screen while the tool appears
// to hang.
func LiveToken(ctx context.Context, sess SSOSessionConfig) (string, error) {
	if token, err := SilentToken(ctx, sess); err == nil {
		return token, nil
	}
	return Login(ctx, sess)
}

// NeedsReauth reports whether err means the SSO session can no longer be used and the
// device-auth flow is the fix — as opposed to a network blip, a throttle, or an IAM
// permission gap, none of which a sign-in would help.
//
// It is deliberately a tight allowlist. ErrLoginRequired is the signal SilentToken and the
// background renewal already raise; the OIDC types cover a refresh token the Identity Center
// rejected; and the STS/SSO API error codes cover a role-credential or API call made with a
// token that has since expired. AccessDenied and UnauthorizedOperation are NOT included —
// those are "this identity lacks the permission", which a fresh sign-in as the same identity
// does not change, and routing them into a browser flow would burn a device code on a wall.
func NeedsReauth(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrLoginRequired) {
		return true
	}
	var invalidGrant *ssooidctypes.InvalidGrantException
	var expiredOIDC *ssooidctypes.ExpiredTokenException
	if errors.As(err, &invalidGrant) || errors.As(err, &expiredOIDC) {
		return true
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "ExpiredToken", "ExpiredTokenException", "UnauthorizedException", "ForbiddenException":
			return true
		}
	}
	// String fallback, matching the pattern the polling loop and isSessionEnded already use
	// for environments where the typed error does not survive wrapping. Kept in sync with the
	// smithy.APIError codes above — "ExpiredToken" also matches "ExpiredTokenException" as a
	// substring, so only the other two needed adding here.
	msg := err.Error()
	return strings.Contains(msg, "ExpiredToken") ||
		strings.Contains(msg, "InvalidGrantException") ||
		strings.Contains(msg, "UnauthorizedException") ||
		strings.Contains(msg, "ForbiddenException")
}

// isSessionEnded distinguishes "the Identity Center session rejected this refresh token"
// from every other way a refresh can fail. The OIDC service answers the former with
// InvalidGrantException (dead/revoked token) or ExpiredTokenException; matched as typed
// errors first, with the code-string fallback the rest of this file already uses for the
// polling loop's AuthorizationPending checks.
func isSessionEnded(err error) bool {
	var invalidGrant *ssooidctypes.InvalidGrantException
	var expired *ssooidctypes.ExpiredTokenException
	if errors.As(err, &invalidGrant) || errors.As(err, &expired) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "InvalidGrantException") || strings.Contains(msg, "ExpiredTokenException")
}

// validate makes the cheapest authenticated call available to prove a token still works.
func validate(ctx context.Context, sess SSOSessionConfig, token string) error {
	cfg, err := awscfg.Load(ctx, config.WithRegion(sess.Region))
	if err != nil {
		return err
	}
	_, err = sso.NewFromConfig(cfg).ListAccounts(ctx, &sso.ListAccountsInput{
		AccessToken: aws.String(token),
		MaxResults:  aws.Int32(1),
	})
	return err
}

// ListAccounts returns all SSO accounts for the given token.
func ListAccounts(ctx context.Context, sess SSOSessionConfig, token string) ([]Account, error) {
	cfg, err := awscfg.Load(ctx, config.WithRegion(sess.Region))
	if err != nil {
		return nil, err
	}
	client := sso.NewFromConfig(cfg)

	var accounts []Account
	var nextToken *string
	for {
		out, err := client.ListAccounts(ctx, &sso.ListAccountsInput{
			AccessToken: aws.String(token),
			NextToken:   nextToken,
		})
		if err != nil {
			return nil, fmt.Errorf("list accounts: %w", err)
		}
		for _, a := range out.AccountList {
			accounts = append(accounts, Account{
				ID:   aws.ToString(a.AccountId),
				Name: aws.ToString(a.AccountName),
			})
		}
		if out.NextToken == nil {
			break
		}
		nextToken = out.NextToken
	}
	sort.Slice(accounts, func(i, j int) bool {
		return accounts[i].Name < accounts[j].Name
	})
	return accounts, nil
}

// ListRoles returns all roles for the given account.
func ListRoles(ctx context.Context, sess SSOSessionConfig, token, accountID string) ([]string, error) {
	cfg, err := awscfg.Load(ctx, config.WithRegion(sess.Region))
	if err != nil {
		return nil, err
	}
	client := sso.NewFromConfig(cfg)

	var roles []string
	var nextToken *string
	for {
		out, err := client.ListAccountRoles(ctx, &sso.ListAccountRolesInput{
			AccessToken: aws.String(token),
			AccountId:   aws.String(accountID),
			NextToken:   nextToken,
		})
		if err != nil {
			return nil, fmt.Errorf("list roles: %w", err)
		}
		for _, r := range out.RoleList {
			roles = append(roles, aws.ToString(r.RoleName))
		}
		if out.NextToken == nil {
			break
		}
		nextToken = out.NextToken
	}
	sort.Strings(roles)
	return roles, nil
}

// GetRoleCredentials fetches short-lived credentials for an account+role.
func GetRoleCredentials(ctx context.Context, sess SSOSessionConfig, token, accountID, role string) (*Session, error) {
	cfg, err := awscfg.Load(ctx, config.WithRegion(sess.Region))
	if err != nil {
		return nil, err
	}
	client := sso.NewFromConfig(cfg)

	out, err := client.GetRoleCredentials(ctx, &sso.GetRoleCredentialsInput{
		AccessToken: aws.String(token),
		AccountId:   aws.String(accountID),
		RoleName:    aws.String(role),
	})
	if err != nil {
		return nil, fmt.Errorf("get role credentials: %w", err)
	}
	s := &Session{
		AccessKeyID:     aws.ToString(out.RoleCredentials.AccessKeyId),
		SecretAccessKey: aws.ToString(out.RoleCredentials.SecretAccessKey),
		SessionToken:    aws.ToString(out.RoleCredentials.SessionToken),
		Region:          sess.Region,
	}
	s.Expires = roleCredentialExpiry(out.RoleCredentials.Expiration)
	return s, nil
}

// unknownRoleExpiryFallback is the synthetic deadline roleCredentialExpiry assigns when AWS's
// response omits Expiration. Short enough that a caller re-asks well before the underlying
// one-hour STS credentials could actually be expired.
const unknownRoleExpiryFallback = 15 * time.Minute

// roleCredentialExpiry converts the SDK's raw epoch-millisecond Expiration into the Expires
// value a Session carries. Expiration is 0 when AWS's response did not say — these are still
// one-hour STS credentials regardless, so a zero here must not read as "never expires" to
// every consumer of a Session: the TUI's background renewal (internal/tui/creds.go) and the
// loopback credential server (internal/credserver.KeepFresh) both treat a zero Expires as
// exactly that and would stop renewing forever. A conservative synthetic deadline keeps them
// re-asking instead of riding dead keys until something downstream fails outright.
func roleCredentialExpiry(epochMillis int64) time.Time {
	if epochMillis != 0 {
		return time.UnixMilli(epochMillis)
	}
	return time.Now().Add(unknownRoleExpiryFallback)
}

// defaultProfileRegion is used when a named profile sets no region of its own. It matches
// what the picker assumed before profiles resolved their own region.
const defaultProfileRegion = "us-east-1"

// ProfileSession resolves credentials for a named [profile] block by running the SDK's own
// chain for that profile, so static keys, SSO-backed, and assume-role profiles all work.
//
// The profile path used to fabricate a Session with empty credential fields and rely on
// setting AWS_PROFILE in this process. That could not work: every consumer feeds those
// fields to credentials.NewStaticCredentialsProvider, which rejects empty values outright
// ("static credentials are empty"), so listing instances or opening a session under a named
// profile failed at the first API call. Resolving real credentials here fixes every caller
// at once and keeps profiles and SSO sessions interchangeable from that point on.
func ProfileSession(ctx context.Context, name string) (*Session, error) {
	cfg, err := awscfg.Load(ctx, config.WithSharedConfigProfile(name))
	if err != nil {
		return nil, fmt.Errorf("loading profile %s: %w", name, err)
	}

	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolving credentials for profile %s: %w", name, err)
	}

	region := cfg.Region
	if region == "" {
		region = defaultProfileRegion
	}

	s := &Session{
		AccessKeyID:     creds.AccessKeyID,
		SecretAccessKey: creds.SecretAccessKey,
		SessionToken:    creds.SessionToken,
		Region:          region,
		ProfileName:     name,
		Label:           "profile:" + name,
	}
	// Long-lived IAM keys never expire; only report a deadline the provider actually set.
	if creds.CanExpire {
		s.Expires = creds.Expires
	}
	return s, nil
}
