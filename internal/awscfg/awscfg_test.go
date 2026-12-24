package awscfg

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/sso"
)

func isolate(t *testing.T, configFile string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte(configFile), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"AWS_CONFIG_FILE": path, "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "credentials"),
		"AWS_REGION": "us-east-1", "AWS_PROFILE": "", "AWS_MAX_ATTEMPTS": "", "AWS_RETRY_MODE": "",
		"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "",
	} {
		t.Setenv(k, v)
	}
}

// longestDelay is the largest of many jittered delays after the first attempt: about 2s with the
// old backoff, at most 50ms with the SDK's new one.
func longestDelay(t *testing.T, r aws.Retryer) time.Duration {
	t.Helper()
	var longest time.Duration
	for range 300 {
		d, err := r.RetryDelay(1, errors.New("connection refused"))
		if err != nil {
			t.Fatal(err)
		}
		longest = max(longest, d)
	}
	return longest
}

func TestLoadKeepsOldBackoff(t *testing.T) {
	for _, mode := range []string{"", "standard", "adaptive"} {
		t.Run("mode="+mode, func(t *testing.T) {
			isolate(t, "")
			t.Setenv("AWS_RETRY_MODE", mode)
			cfg, err := Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			r := cfg.Retryer()
			if got := longestDelay(t, r); got < 1500*time.Millisecond || got > 2*time.Second {
				t.Errorf("longest first delay = %v, want just under 2s", got)
			}
			if _, adaptive := r.(*retry.AdaptiveMode); adaptive != (mode == "adaptive") {
				t.Errorf("mode %q gave a %T", mode, r)
			}
		})
	}
}

// The user's attempt limit reaches a real client, through the retryer Load installs.
func TestLoadKeepsMaxAttempts(t *testing.T) {
	isolate(t, "")
	t.Setenv("AWS_MAX_ATTEMPTS", "2")
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	t.Setenv("AWS_ENDPOINT_URL_SSO", srv.URL)
	cfg, err := Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sso.NewFromConfig(cfg).ListAccounts(context.Background(), &sso.ListAccountsInput{
		AccessToken: aws.String("t"),
	}); err == nil {
		t.Fatal("ListAccounts succeeded against a server that always returns 503")
	}
	if calls != 2 {
		t.Errorf("%d attempts, want the user's 2", calls)
	}
}
