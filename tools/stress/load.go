package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const requestTimeout = 15 * time.Second

func (e *env) client(http2, keepAlive bool) *http.Client {
	tlsCfg := &tls.Config{InsecureSkipVerify: true}
	if !http2 {
		tlsCfg.NextProtos = []string{"http/1.1"}
	}
	return &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{
			DialContext:         e.dial,
			TLSClientConfig:     tlsCfg,
			ForceAttemptHTTP2:   http2,
			DisableKeepAlives:   !keepAlive,
			DisableCompression:  true,
			MaxIdleConnsPerHost: 4096,
		},
	}
}

func get(ctx context.Context, c *http.Client, path string) error {
	return do(ctx, c, http.MethodGet, path, nil, smallBody)
}

// post sends body to the echo endpoint and checks it comes back intact.
func post(ctx context.Context, c *http.Client, body []byte) error {
	return do(ctx, c, http.MethodPost, "/echo", body, len(body))
}

func do(ctx context.Context, c *http.Client, method, path string, body []byte, wantLen int) error {
	req, err := http.NewRequestWithContext(ctx, method, "https://"+appHost+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s: status %d", method, path, resp.StatusCode)
	}
	if len(got) != wantLen || (body != nil && !bytes.Equal(got, body)) {
		return fmt.Errorf("%s %s: corrupted response (%d bytes, want %d)", method, path, len(got), wantLen)
	}
	return nil
}

type result struct {
	latencies []time.Duration // sorted
	errs      int
	firstErr  error
	elapsed   time.Duration
	unsent    int
}

func (r *result) rate() float64 { return float64(len(r.latencies)) / r.elapsed.Seconds() }

func (r *result) pct(p float64) time.Duration {
	if len(r.latencies) == 0 {
		return 0
	}
	return r.latencies[min(int(p*float64(len(r.latencies))), len(r.latencies)-1)]
}

func (r *result) String() string {
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	return fmt.Sprintf("%6.0f req/s  p50 %7.2fms  p99 %7.2fms  max %7.2fms  errors %d",
		r.rate(), ms(r.pct(.5)), ms(r.pct(.99)), ms(r.pct(1)), r.errs)
}

func (r *result) err() error {
	if r.errs > 0 {
		return fmt.Errorf("%d requests failed, first: %w", r.errs, r.firstErr)
	}
	if len(r.latencies) == 0 {
		return fmt.Errorf("no requests completed")
	}
	return nil
}

// load runs fn from workers goroutines for d. With a rate, requests follow a
// fixed schedule and latency counts from the scheduled time, so queueing
// behind a stalled proxy is not hidden. With rate 0, workers run flat out.
func load(ctx context.Context, workers, rate int, d time.Duration, fn func(worker, n int) error) *result {
	var (
		next atomic.Int64
		mu   sync.Mutex
		wg   sync.WaitGroup
		res  result
	)
	start := time.Now()
	end := start.Add(d)
	// Let a backlog clear briefly, then give up on it.
	cutoff := end.Add(500 * time.Millisecond)
	for w := range workers {
		wg.Go(func() {
			var lat []time.Duration
			var errs int
			var firstErr error
			for ctx.Err() == nil {
				n := int(next.Add(1) - 1)
				begin := time.Now()
				if rate > 0 {
					begin = start.Add(time.Duration(n) * time.Second / time.Duration(rate))
				}
				if !begin.Before(end) || time.Now().After(cutoff) {
					break
				}
				if sleep(ctx, time.Until(begin)) != nil {
					break
				}
				if err := fn(w, n); err != nil {
					if errs++; firstErr == nil {
						firstErr = err
					}
					continue
				}
				lat = append(lat, time.Since(begin))
			}
			mu.Lock()
			defer mu.Unlock()
			res.latencies = append(res.latencies, lat...)
			res.errs += errs
			if res.firstErr == nil {
				res.firstErr = firstErr
			}
		})
	}
	wg.Wait()
	res.elapsed = time.Since(start)
	if rate > 0 {
		res.unsent = max(0, int(d.Seconds()*float64(rate))-len(res.latencies)-res.errs)
	}
	slices.Sort(res.latencies)
	return &res
}

// each runs fn n times with bounded concurrency and returns the first error.
func each(n, concurrency int, fn func(i int) error) error {
	var next atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, concurrency)
	for range min(n, concurrency) {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < n; i = int(next.Add(1) - 1) {
				if err := fn(i); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	return <-errs
}
