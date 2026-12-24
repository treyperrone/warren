// Package awscfg loads the AWS SDK configuration every warren client shares.
package awscfg

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
)

// retryBaseDelay is the backoff base for a network error or a 5xx. aws-sdk-go-v2 v1.49 lowered
// its default from 1s to 50ms, which puts all three attempts inside about 100ms: a short outage
// (Wi-Fi rejoining after sleep) then fails every one, and a failed token check or refresh turns
// into a browser sign-in although the session is still good.
const retryBaseDelay = time.Second

// Load is config.LoadDefaultConfig with that backoff. The retryer is set after loading, not with
// config.WithRetryer, which would make the SDK skip the user's AWS_MAX_ATTEMPTS and
// AWS_RETRY_MODE. Adaptive mode is left alone: it is an explicit choice with its own backoff.
func Load(ctx context.Context, opts ...func(*config.LoadOptions) error) (aws.Config, error) {
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return cfg, err
	}
	if cfg.Retryer == nil && cfg.RetryMode != aws.RetryModeAdaptive {
		cfg.Retryer = func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) { o.BaseDelay = retryBaseDelay })
		}
	}
	return cfg, nil
}
