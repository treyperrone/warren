package aws

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/treyperrone/warren/internal/testenv"
)

// stamp renders an RFC3339 timestamp offset from now, the way the SSO cache stores expiries.
func stamp(d time.Duration) string {
	return time.Now().Add(d).UTC().Format(time.RFC3339)
}

// fakeHome points HOME at a temp dir and returns the SSO cache path inside it, so cache
// tests never touch the real ~/.aws.
func fakeHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	testenv.SetHome(t, home)
	cache := filepath.Join(home, ".aws", "sso", "cache")
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	return cache
}

func writeCacheFile(t *testing.T, dir, name string, rec tokenRecord) {
	t.Helper()
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// roleCredentialExpiry is what stops a zero Expiration from AWS reading as "never expires" to
// every consumer of a Session — internal/tui/creds.go's needsCredRefresh and
// internal/credserver.KeepFresh both treat a zero Expires exactly that way and would stop
// renewing an otherwise real one-hour STS credential forever.
func TestRoleCredentialExpiryUsesTheRealValue(t *testing.T) {
	want := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	got := roleCredentialExpiry(want.UnixMilli())
	if !got.Equal(want) {
		t.Errorf("roleCredentialExpiry(%d) = %v, want %v", want.UnixMilli(), got, want)
	}
}

func TestRoleCredentialExpirySynthesizesAFallbackWhenAWSOmitsIt(t *testing.T) {
	before := time.Now()
	got := roleCredentialExpiry(0)
	after := time.Now()

	if got.IsZero() {
		t.Fatal("got the zero value — every downstream consumer reads that as \"never expires\"")
	}
	if got.Before(before.Add(unknownRoleExpiryFallback)) || got.After(after.Add(unknownRoleExpiryFallback)) {
		t.Errorf("got = %v, want roughly now+%s", got, unknownRoleExpiryFallback)
	}
}

func TestLive(t *testing.T) {
	tests := []struct {
		name string
		ts   string
		want bool
	}{
		{"future", stamp(time.Hour), true},
		{"past", stamp(-time.Hour), false},
		{"inside skew window", stamp(30 * time.Second), false},
		{"unparseable", "not-a-timestamp", false},
		{"empty", "", false},
	}
	for _, tc := range tests {
		if got := live(tc.ts); got != tc.want {
			t.Errorf("%s: live(%q) = %v, want %v", tc.name, tc.ts, got, tc.want)
		}
	}
}

func TestParseConfigScopes(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".aws"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := `#[profile commented-out]
#sso_start_url = https://ignore.example.com/start

[sso-session with-scopes]
sso_start_url = https://one.example.com/start
sso_region = us-east-1
sso_registration_scopes = sso:account:access, codewhisperer:completions

[sso-session no-scopes]
sso_start_url = https://two.example.com/start
sso_region = us-west-2

[profile real]
region = us-east-1
`
	if err := os.WriteFile(filepath.Join(home, ".aws", "config"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}

	sessions, profiles, err := ParseConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("got %d sessions, want 2: %+v", len(sessions), sessions)
	}

	// Commented-out blocks must not become profiles.
	if len(profiles) != 1 || profiles[0].Name != "real" {
		t.Errorf("got profiles %+v, want just [real]", profiles)
	}

	want := []string{"sso:account:access", "codewhisperer:completions"}
	got := sessions[0].scopes()
	if len(got) != len(want) {
		t.Fatalf("scopes = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("scopes[%d] = %q, want %q (whitespace should be trimmed)", i, got[i], want[i])
		}
	}

	// A session with no scopes configured must still register with the default, or AWS
	// issues no refresh token.
	if got := sessions[1].scopes(); len(got) != 1 || got[0] != "sso:account:access" {
		t.Errorf("default scopes = %v, want [sso:account:access]", got)
	}
}

// A hand-edited config with trailing whitespace inside the header brackets — "[sso-session
// foo ]" — used to name a session literally called "foo " (a trailing space): invisible,
// unmatchable against a profile's sso_session, and unreachable by anything that later
// compares names, with no error surfaced anywhere.
func TestParseConfigTrimsHeaderNameWhitespace(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)
	if err := os.MkdirAll(filepath.Join(home, ".aws"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := "[sso-session foo ]\n" +
		"sso_start_url = https://one.example.com/start\n" +
		"sso_region = us-east-1\n" +
		"\n" +
		"[profile bar ]\n" +
		"sso_session = foo\n" +
		"sso_account_id = 111111111111\n" +
		"sso_role_name = Admin\n"
	if err := os.WriteFile(filepath.Join(home, ".aws", "config"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}

	sessions, profiles, err := ParseConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Name != "foo" {
		t.Fatalf("sessions = %+v, want exactly one named %q", sessions, "foo")
	}
	if len(profiles) != 1 || profiles[0].Name != "bar" {
		t.Fatalf("profiles = %+v, want exactly one named %q", profiles, "bar")
	}
	if profiles[0].SSOSession != "foo" {
		t.Errorf("profile's SSOSession = %q, want it to match the trimmed session name", profiles[0].SSOSession)
	}
}

func TestCanRefresh(t *testing.T) {
	full := tokenRecord{
		RefreshToken:          "rt",
		ClientID:              "cid",
		ClientSecret:          "secret",
		RegistrationExpiresAt: stamp(24 * time.Hour),
	}
	if !full.canRefresh() {
		t.Error("complete record should be refreshable")
	}

	var nilRec *tokenRecord
	if nilRec.canRefresh() {
		t.Error("nil record must not be refreshable")
	}

	// Each missing piece independently kills refresh.
	noRT := full
	noRT.RefreshToken = ""
	noID := full
	noID.ClientID = ""
	noSecret := full
	noSecret.ClientSecret = ""
	deadReg := full
	deadReg.RegistrationExpiresAt = stamp(-time.Minute)

	for name, rec := range map[string]tokenRecord{
		"no refresh token":     noRT,
		"no client id":         noID,
		"no client secret":     noSecret,
		"expired registration": deadReg,
		"absent registration":  {RefreshToken: "rt", ClientID: "cid", ClientSecret: "secret"},
	} {
		if rec.canRefresh() {
			t.Errorf("%s: should not be refreshable", name)
		}
	}
}

func TestCachedRecordPrefersLiveToken(t *testing.T) {
	cache := fakeHome(t)
	const url = "https://one.example.com/start"

	writeCacheFile(t, cache, "expired.json", tokenRecord{
		StartURL:              url,
		AccessToken:           "stale",
		ExpiresAt:             stamp(-time.Hour),
		RefreshToken:          "rt",
		ClientID:              "cid",
		ClientSecret:          "secret",
		RegistrationExpiresAt: stamp(24 * time.Hour),
	})
	writeCacheFile(t, cache, "fresh.json", tokenRecord{
		StartURL:    url,
		AccessToken: "good",
		ExpiresAt:   stamp(time.Hour),
	})

	rec := cachedRecord(url)
	if rec == nil {
		t.Fatal("got nil, want the live record")
	}
	if rec.AccessToken != "good" {
		t.Errorf("AccessToken = %q, want %q — a live token must win over a stale one", rec.AccessToken, "good")
	}
}

func TestCachedRecordFallsBackToRefreshable(t *testing.T) {
	cache := fakeHome(t)
	const url = "https://one.example.com/start"

	// Expired access token, but the refresh material is intact — the whole point of the
	// change is that this is still worth returning.
	writeCacheFile(t, cache, "expired.json", tokenRecord{
		StartURL:              url,
		AccessToken:           "stale",
		ExpiresAt:             stamp(-time.Hour),
		RefreshToken:          "rt",
		ClientID:              "cid",
		ClientSecret:          "secret",
		RegistrationExpiresAt: stamp(24 * time.Hour),
	})

	rec := cachedRecord(url)
	if rec == nil {
		t.Fatal("got nil; an expired-but-refreshable record must still be returned")
	}
	if !rec.canRefresh() {
		t.Error("returned record should be refreshable")
	}
}

func TestCachedRecordIgnoresOtherStartURLs(t *testing.T) {
	cache := fakeHome(t)

	writeCacheFile(t, cache, "other.json", tokenRecord{
		StartURL:    "https://someone-else.example.com/start",
		AccessToken: "not-ours",
		ExpiresAt:   stamp(time.Hour),
	})
	// Also drop in a non-JSON file and a malformed one; neither should panic or match.
	if err := os.WriteFile(filepath.Join(cache, "botched.json"), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "README.txt"), []byte("ignore me"), 0600); err != nil {
		t.Fatal(err)
	}

	if rec := cachedRecord("https://one.example.com/start"); rec != nil {
		t.Errorf("got %+v, want nil for an unrelated start URL", rec)
	}
}

func TestCachedRecordNoCacheDir(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home) // no .aws/sso/cache at all
	if rec := cachedRecord("https://one.example.com/start"); rec != nil {
		t.Errorf("got %+v, want nil when the cache dir is absent", rec)
	}
}

func TestWriteRecordRoundTrip(t *testing.T) {
	fakeHome(t)
	const url = "https://one.example.com/start"

	in := &tokenRecord{
		StartURL:              url,
		Region:                "us-east-1",
		AccessToken:           "at",
		ExpiresAt:             stamp(time.Hour),
		RefreshToken:          "rt",
		ClientID:              "cid",
		ClientSecret:          "secret",
		RegistrationExpiresAt: stamp(24 * time.Hour),
	}
	writeRecord(in)

	out := cachedRecord(url)
	if out == nil {
		t.Fatal("wrote a record but read back nil")
	}
	// The refresh material surviving the round trip is what makes silent renewal work.
	if out.RefreshToken != "rt" || out.ClientID != "cid" || out.ClientSecret != "secret" {
		t.Errorf("refresh material lost: %+v", out)
	}
	if out.Region != "us-east-1" {
		t.Errorf("Region = %q, want us-east-1", out.Region)
	}
	if !out.canRefresh() {
		t.Error("round-tripped record should be refreshable")
	}
}

// writeRecord must not leave a temp file behind, and a concurrent reader mid-write must never
// see a truncated file — proven indirectly here by checking no .tmp survives and the final
// content round-trips, which a truncate-in-place WriteFile cannot guarantee under a crash.
func TestWriteRecordLeavesNoTempFile(t *testing.T) {
	cache := fakeHome(t)
	writeRecord(&tokenRecord{StartURL: "https://one.example.com/start", AccessToken: "at", ExpiresAt: stamp(time.Hour)})

	entries, err := os.ReadDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover temp file %q — the rename never happened or cleanup was skipped", e.Name())
		}
	}
}

// Windows's MoveFileEx onto an existing destination isn't the single atomic swap POSIX rename
// is, and can transiently fail under contention from a concurrent reader — this proves
// renameReplacingExisting retries rather than giving up on the first failure, using a
// destination directory that doesn't exist as a stand-in for "doomed no matter how many times
// we try," since that is reliably reproducible on any OS, unlike the real Windows race.
func TestRenameReplacingExistingRetries(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	renameReplacingExisting(src, filepath.Join(dir, "does-not-exist", "dest"))
	elapsed := time.Since(start)

	const wantMinimum = 39 * 20 * time.Millisecond // 40 attempts, 39 waits between them
	if elapsed < wantMinimum {
		t.Errorf("gave up after %s, want at least %s — looks like it did not retry", elapsed, wantMinimum)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source file gone after a rename that never succeeded: %v", err)
	}
}

// The ordinary case must still behave exactly like a plain os.Rename.
func TestRenameReplacingExistingSucceedsOnTheFirstTry(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dest := filepath.Join(dir, "dest")
	if err := os.WriteFile(src, []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("stale"), 0600); err != nil {
		t.Fatal(err) // renaming onto an existing destination is the case that matters here
	}

	renameReplacingExisting(src, dest)

	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "content" {
		t.Errorf("dest = %q, want the renamed content", got)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source still exists after a successful rename: err = %v", err)
	}
}

func TestReadFileRetryingRetries(t *testing.T) {
	start := time.Now()
	_, err := readFileRetrying(filepath.Join(t.TempDir(), "never-existed"))
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("readFileRetrying = nil error, want one for a file that never exists")
	}
	const wantMinimum = 39 * 20 * time.Millisecond
	if elapsed < wantMinimum {
		t.Errorf("gave up after %s, want at least %s — looks like it did not retry", elapsed, wantMinimum)
	}
}

func TestReadFileRetryingSucceedsOnTheFirstTry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := readFileRetrying(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Errorf("got %q, want %q", got, "hello")
	}
}

// The bug: two readers/writers of the same cache file (the AWS CLI, or a second warren
// process) can both try to refresh a start URL near expiry. The loser's refresh token is
// already rotated out from under it, so AWS rejects it with the same InvalidGrantException a
// truly-dead session would produce — staleRefreshRace is what tells the two apart before
// SilentToken poisons the learned session-ceiling estimate or hands the caller a spurious
// re-auth prompt over what was actually a benign race.
func TestStaleRefreshRaceDetectsAWinningConcurrentRefresh(t *testing.T) {
	cache := fakeHome(t)
	const url = "https://one.example.com/start"
	writeCacheFile(t, cache, "fresh.json", tokenRecord{
		StartURL: url, AccessToken: "winner-token", ExpiresAt: stamp(time.Hour),
	})

	token, raced := staleRefreshRace(url, "loser-token")

	if !raced {
		t.Fatal("raced = false, want true — a different, live token is now cached")
	}
	if token != "winner-token" {
		t.Errorf("token = %q, want winner-token", token)
	}
}

func TestStaleRefreshRaceIgnoresItsOwnStaleToken(t *testing.T) {
	cache := fakeHome(t)
	const url = "https://one.example.com/start"
	// The cache still holds exactly the token this call started with — nobody else won a
	// race, the session really did end.
	writeCacheFile(t, cache, "same.json", tokenRecord{
		StartURL: url, AccessToken: "mine", ExpiresAt: stamp(time.Hour),
	})

	if _, raced := staleRefreshRace(url, "mine"); raced {
		t.Error("raced = true for the caller's own unchanged token")
	}
}

func TestStaleRefreshRaceIgnoresAnExpiredWinner(t *testing.T) {
	cache := fakeHome(t)
	const url = "https://one.example.com/start"
	writeCacheFile(t, cache, "expired.json", tokenRecord{
		StartURL: url, AccessToken: "also-dead", ExpiresAt: stamp(-time.Hour),
	})

	if _, raced := staleRefreshRace(url, "loser-token"); raced {
		t.Error("raced = true for a token that is itself already expired")
	}
}

func TestStaleRefreshRaceNoCache(t *testing.T) {
	fakeHome(t)
	if _, raced := staleRefreshRace("https://one.example.com/start", "loser-token"); raced {
		t.Error("raced = true with nothing cached at all")
	}
}

func TestWriteRecordDoesNotClobberForeignCacheFiles(t *testing.T) {
	cache := fakeHome(t)
	const url = "https://one.example.com/start"

	// Stand in for a file the AWS CLI owns, including a field we do not model.
	cliFile := filepath.Join(cache, "0123456789abcdef.json")
	cliRaw := `{"startUrl":"` + url + `","accessToken":"cli-token","expiresAt":"` +
		stamp(time.Hour) + `","someFieldWeDoNotModel":"keep me"}`
	if err := os.WriteFile(cliFile, []byte(cliRaw), 0600); err != nil {
		t.Fatal(err)
	}

	writeRecord(&tokenRecord{StartURL: url, AccessToken: "ours", ExpiresAt: stamp(time.Hour)})

	after, err := os.ReadFile(cliFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != cliRaw {
		t.Errorf("the CLI's cache file was modified:\n before: %s\n after:  %s", cliRaw, after)
	}
}

func TestAwaitRefreshRaceSeesAWinnerThatWritesLate(t *testing.T) {
	cache := fakeHome(t)
	const url = "https://one.example.com/start"
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(200 * time.Millisecond)
		writeCacheFile(t, cache, "fresh.json", tokenRecord{
			StartURL: url, AccessToken: "winner-token", ExpiresAt: stamp(time.Hour),
		})
	}()
	token, raced := awaitRefreshRace(context.Background(), url, "loser-token")
	<-done
	if !raced || token != "winner-token" {
		t.Errorf("got %q, %v: a refresh won milliseconds later was reported as an ended session", token, raced)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, raced := awaitRefreshRace(ctx, "https://other.example.com/start", "x"); raced {
		t.Error("raced = true with nothing cached")
	}
}
