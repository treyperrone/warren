// Package awscfg loads the AWS SDK configuration every warren client shares.
package awscfg

import (
	"context"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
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
	newRetryer := func(extra ...func(*retry.StandardOptions)) aws.Retryer {
		std := append([]func(*retry.StandardOptions){oldBackoff}, extra...)
		var r aws.Retryer
		if cfg.RetryMode == aws.RetryModeAdaptive {
			r = retry.NewAdaptiveMode(func(o *retry.AdaptiveModeOptions) {
				o.StandardOptions = append(o.StandardOptions, std...)
			})
		} else {
			r = retry.NewStandard(std...)
		}
		if cfg.RetryMaxAttempts > 0 {
			r = retry.AddWithMaxAttempts(r, cfg.RetryMaxAttempts)
		}
		return r
	}

	again := append(opts[:len(opts):len(opts)],
		config.WithRetryer(func() aws.Retryer { return newRetryer() }),
		// The SDK's own rule for this client (ECS, EKS, CloudShell credentials), which it drops
		// once a retryer is configured: a plain-text 429 is worth another try.
		config.WithEndpointCredentialOptions(func(o *endpointcreds.Options) {
			o.Retryer = newRetryer(retryStatus429)
		}))
	if cfg.DefaultsMode == aws.DefaultsModeAuto {
		// Auto probes the EC2 metadata service, which takes seconds to time out off EC2. The first
		// load has the answer; copied below.
		again = append(again, config.WithDefaultsMode(aws.DefaultsModeLegacy))
	}
	out, err := config.LoadDefaultConfig(ctx, again...)
	out.DefaultsMode, out.RuntimeEnvironment = cfg.DefaultsMode, cfg.RuntimeEnvironment
	return out, err
}

func retryStatus429(o *retry.StandardOptions) {
	o.Retryables = append(o.Retryables, retry.RetryableHTTPStatusCode{
		Codes: map[int]struct{}{http.StatusTooManyRequests: {}},
	})
}
