package awscfg

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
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

func TestLoadKeepsMaxAttempts(t *testing.T) {
	isolate(t, "")
	t.Setenv("AWS_MAX_ATTEMPTS", "7")
	cfg, err := Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Retryer().MaxAttempts(); got != 7 {
		t.Errorf("MaxAttempts = %d, want the user's 7", got)
	}
}

type failing struct {
	mu    sync.Mutex
	times []time.Time
}

func (f *failing) Do(*http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.times = append(f.times, time.Now())
	return nil, &retryable{}
}

type retryable struct{}

func (*retryable) Error() string        { return "connection reset" }
func (*retryable) RetryableError() bool { return true }

// A profile's credentials come from clients the SDK builds during the load; they need the old
// backoff as much as warren's own clients do.
func TestLoadReachesProfileCredentialClients(t *testing.T) {
	isolate(t, `[profile base]
aws_access_key_id = a
aws_secret_access_key = b
[profile role]
role_arn = arn:aws:iam::123456789012:role/x
source_profile = base
`)
	// Jitter can make one run short, so take the longest of several. The new backoff can't pass
	// 150ms in total.
	var longest time.Duration
	for range 4 {
		f := &failing{}
		cfg, err := Load(context.Background(), config.WithSharedConfigProfile("role"), config.WithHTTPClient(f))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.Credentials.Retrieve(context.Background()); err == nil {
			t.Fatal("credentials resolved through a transport that always fails")
		}
		if len(f.times) != 3 {
			t.Fatalf("%d attempts, want 3", len(f.times))
		}
		longest = max(longest, f.times[2].Sub(f.times[0]))
		if longest > 500*time.Millisecond {
			return
		}
	}
	t.Errorf("all attempts spent within %v: the credential client has the SDK's short backoff", longest)
}

// The container-credentials endpoint may throttle with a plain-text 429, which the SDK retries
// only while no retryer is configured.
func TestLoadRetriesContainerCredentials429(t *testing.T) {
	isolate(t, "")
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"AccessKeyId":"a","SecretAccessKey":"b","Token":"c","Expiration":"2099-01-01T00:00:00Z"}`)
	}))
	defer srv.Close()
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", srv.URL)
	cfg, err := Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Credentials.Retrieve(context.Background()); err != nil || calls != 2 {
		t.Errorf("err = %v after %d calls, want success on the second", err, calls)
	}
}

// Auto defaults mode asks the EC2 metadata service where it is running: once per load, not twice.
func TestLoadProbesMetadataOnce(t *testing.T) {
	probes := func(load func(context.Context, ...func(*config.LoadOptions) error) (aws.Config, error)) (int, aws.Config) {
		var mu sync.Mutex
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			n++
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()
		t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", srv.URL)
		cfg, err := load(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return n, cfg
	}
	isolate(t, "")
	t.Setenv("AWS_DEFAULTS_MODE", "auto")
	want, _ := probes(config.LoadDefaultConfig)
	got, cfg := probes(Load)
	if want == 0 || got != want {
		t.Errorf("metadata requests = %d, want the SDK's own %d", got, want)
	}
	if cfg.DefaultsMode != aws.DefaultsModeAuto {
		t.Errorf("DefaultsMode = %q, want the user's auto", cfg.DefaultsMode)
	}
}
