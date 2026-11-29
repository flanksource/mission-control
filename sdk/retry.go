package sdk

import (
	"time"

	"github.com/flanksource/mission-control-sdk/go/retry"
)

func shouldRetry(method, path string, status int, err error) bool {
	return retry.ShouldRetry(method, path, status, err)
}

func neverSent(err error) bool {
	return retry.NeverSent(err)
}

type RetryPolicy = retry.Policy

func WithRetry(retries int, delay time.Duration) ClientOption {
	return func(c *Client) {
		c.retry = RetryPolicy{Retries: retries, Delay: delay}
	}
}
