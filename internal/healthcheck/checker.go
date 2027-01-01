package healthcheck

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

type HTTPChecker struct {
	client *http.Client
}

func NewHTTPChecker(timeout time.Duration) *HTTPChecker {
	return newHTTPCheckerWithClient(&http.Client{
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: timeout,
			}).DialContext,
			DisableKeepAlives:     true,
			MaxIdleConns:          0,
			IdleConnTimeout:       0,
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
		},
	}, timeout)
}

func newHTTPCheckerWithClient(client *http.Client, timeout time.Duration) *HTTPChecker {
	client.Timeout = timeout
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// A redirect is itself a health check result.
		return http.ErrUseLastResponse
	}
	return &HTTPChecker{client: client}
}

// Check treats HTTP 2xx and 3xx responses as healthy.
func (c *HTTPChecker) Check(ctx context.Context, target Target) Result {
	start := time.Now()

	url := fmt.Sprintf("http://%s:%s%s", target.IP, target.Port, target.HealthCheckPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Result{
			Target:  target,
			Healthy: false,
			Err:     fmt.Errorf("failed to create request: %w", err),
			Latency: time.Since(start),
		}
	}

	resp, err := c.client.Do(req)
	latency := time.Since(start)

	if err != nil {
		return Result{
			Target:  target,
			Healthy: false,
			Err:     fmt.Errorf("request failed: %w", err),
			Latency: latency,
		}
	}
	defer resp.Body.Close()

	healthy := resp.StatusCode >= 200 && resp.StatusCode < 400
	var checkErr error
	if !healthy {
		checkErr = fmt.Errorf("unhealthy status code: %d", resp.StatusCode)
	}

	return Result{
		Target:  target,
		Healthy: healthy,
		Err:     checkErr,
		Latency: latency,
	}
}

type RetryConfig struct {
	MaxRetries     int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

// DefaultRetryConfig returns the default retry configuration for initial deployment.
func DefaultRetryConfig() RetryConfig {
	return RetryConfig{
		MaxRetries:     5,
		InitialBackoff: 500 * time.Millisecond,
		MaxBackoff:     8 * time.Second,
	}
}

// CheckWithRetry uses exponential backoff and calls onRetry, if set, before each wait.
func (c *HTTPChecker) CheckWithRetry(ctx context.Context, target Target, config RetryConfig, onRetry func(attempt int, backoff time.Duration)) Result {
	var lastResult Result
	backoff := config.InitialBackoff

	for attempt := 0; attempt <= config.MaxRetries; attempt++ {
		if attempt > 0 {
			if onRetry != nil {
				onRetry(attempt, backoff)
			}

			select {
			case <-ctx.Done():
				return Result{
					Target:  target,
					Healthy: false,
					Err:     ctx.Err(),
					Latency: lastResult.Latency,
				}
			case <-time.After(backoff):
			}

			backoff *= 2
			if backoff > config.MaxBackoff {
				backoff = config.MaxBackoff
			}
		}

		lastResult = c.Check(ctx, target)
		if lastResult.Healthy {
			return lastResult
		}
	}

	if lastResult.Err != nil {
		lastResult.Err = fmt.Errorf("health check failed after %d attempts: %w", config.MaxRetries+1, lastResult.Err)
	} else {
		lastResult.Err = fmt.Errorf("health check failed after %d attempts", config.MaxRetries+1)
	}
	return lastResult
}

// CheckAll checks targets in parallel with at most maxConcurrent checks in flight.
func (c *HTTPChecker) CheckAll(ctx context.Context, targets []Target, maxConcurrent int) []Result {
	if len(targets) == 0 {
		return nil
	}

	if maxConcurrent <= 0 {
		maxConcurrent = 10
	}

	results := make([]Result, len(targets))
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for i, target := range targets {
		select {
		case <-ctx.Done():
			for j := i; j < len(targets); j++ {
				results[j] = Result{
					Target:  targets[j],
					Healthy: false,
					Err:     ctx.Err(),
				}
			}
			wg.Wait()
			return results
		case sem <- struct{}{}:
		}

		wg.Go(func() {
			defer func() { <-sem }()
			results[i] = c.Check(ctx, target)
		})
	}

	wg.Wait()
	return results
}
