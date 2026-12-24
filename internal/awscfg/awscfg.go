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

// Load is config.LoadDefaultConfig with that backoff.
//
// It loads twice. The retryer has to go in as an option, because the SDK builds the clients behind
// a profile's credentials (SSO, assume-role) during the load and one set afterwards never reaches
// them. But given a retryer the SDK stops reading AWS_MAX_ATTEMPTS and AWS_RETRY_MODE (and their
// ~/.aws/config settings), so the first load is there to read those.
func Load(ctx context.Context, opts ...func(*config.LoadOptions) error) (aws.Config, error) {
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil || cfg.Retryer != nil {
		return cfg, err
	}
	mode, attempts := cfg.RetryMode, cfg.RetryMaxAttempts
	retryer := func() aws.Retryer {
		var r aws.Retryer
		if mode == aws.RetryModeAdaptive {
			r = retry.NewAdaptiveMode(func(o *retry.AdaptiveModeOptions) {
				o.StandardOptions = append(o.StandardOptions, oldBackoff)
			})
		} else {
			r = retry.NewStandard(oldBackoff)
		}
		if attempts > 0 {
			r = retry.AddWithMaxAttempts(r, attempts)
		}
		return r
	}
	return config.LoadDefaultConfig(ctx, append(opts[:len(opts):len(opts)], config.WithRetryer(retryer))...)
}
