package awscfg

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func isolate(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_MAX_ATTEMPTS", "")
	t.Setenv("AWS_RETRY_MODE", "")
}

// The delay is jittered, so look at the largest of many: 50ms-based backoff never gets near it.
func TestLoadKeepsOneSecondBackoff(t *testing.T) {
	isolate(t)
	cfg, err := Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Retryer()
	var longest time.Duration
	for range 200 {
		d, err := r.RetryDelay(1, errors.New("connection refused"))
		if err != nil {
			t.Fatal(err)
		}
		longest = max(longest, d)
	}
	if longest < 500*time.Millisecond {
		t.Errorf("longest first backoff = %v, want up to about 1s", longest)
	}
}

func TestLoadKeepsUserRetrySettings(t *testing.T) {
	isolate(t)
	t.Setenv("AWS_MAX_ATTEMPTS", "7")
	cfg, err := Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RetryMaxAttempts != 7 {
		t.Errorf("RetryMaxAttempts = %d, want the user's 7", cfg.RetryMaxAttempts)
	}

	t.Setenv("AWS_RETRY_MODE", "adaptive")
	cfg, err = Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RetryMode != aws.RetryModeAdaptive || cfg.Retryer != nil {
		t.Errorf("adaptive mode was overridden: mode %q, retryer set %v", cfg.RetryMode, cfg.Retryer != nil)
	}
}
