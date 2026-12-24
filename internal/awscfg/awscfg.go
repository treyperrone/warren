// Package awscfg loads the AWS SDK configuration every warren client shares.
package awscfg

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
)

// oldBackoff is the SDK's backoff from before v1.49: a random wait of up to 2s, then up to 4s.
// The new default is up to 50ms, then 100ms, which spends all three attempts almost at once: a
// short outage (Wi-Fi rejoining after sleep) then fails every one, and a failed token check or
// refresh turns into a browser sign-in although the session is still good.
func oldBackoff(o *retry.StandardOptions) {
	o.Backoff = retry.NewExponentialJitterBackoff(retry.DefaultMaxBackoff)
}

// Load is config.LoadDefaultConfig with that backoff for the clients built from the result.
//
// The retryer is set after the load, not with config.WithRetryer. That option also reaches the
// clients the SDK builds for a profile's credentials, and turns off settings of theirs and the
// user's: AWS_MAX_ATTEMPTS, AWS_RETRY_MODE, the container endpoint's 429 retry, the metadata
// client's own attempt count. So a named profile's credential lookup keeps the SDK's defaults,
// short backoff included; failing there shows an error to retry, not a sign-in.
//
// AWS_MAX_ATTEMPTS still applies: each client adds cfg.RetryMaxAttempts to the retryer it is given.
func Load(ctx context.Context, opts ...func(*config.LoadOptions) error) (aws.Config, error) {
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil || cfg.Retryer != nil {
		return cfg, err
	}
	adaptive := cfg.RetryMode == aws.RetryModeAdaptive
	cfg.Retryer = func() aws.Retryer {
		if adaptive {
			return retry.NewAdaptiveMode(func(o *retry.AdaptiveModeOptions) {
				o.StandardOptions = append(o.StandardOptions, oldBackoff)
			})
		}
		return retry.NewStandard(oldBackoff)
	}
	return cfg, nil
}
