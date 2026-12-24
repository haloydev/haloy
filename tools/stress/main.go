// Command stress runs short overload scenarios against the real haloy-proxy
// daemon code on local high ports and fails if requests are dropped.
//
// The proxy and the dummy backend run as child processes, so the reported
// memory, file descriptors and CPU time belong to the proxy alone. All three
// still share one machine: use the results to spot regressions and dropped
// requests, not to state production capacity.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type options struct {
	step    time.Duration
	rates   []int
	conns   int
	sockets int
	slow    int
}

type scenario struct {
	name string
	desc string
	run  func(context.Context, *env, options) error
}

var scenarios = []scenario{
	{"ramp", "rising fixed request rate over HTTP/1.1 and HTTP/2", runRamp},
	{"handshake", "new TLS connection for every request", runHandshake},
	{"websocket", "many open WebSockets", runWebSocket},
	{"slow-backend", "requests piling up on a slow backend", runSlowBackend},
	{"slow-body", "clients trickling request bodies", runSlowBody},
	{"churn", "config pushes, cert reloads and dead backends under load", runChurn},
	// Last, because it stops the proxy.
	{"drain", "SIGTERM with requests in flight", runDrain},
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "child-proxy":
			childProxy(os.Args[2:])
			return
		case "child-backend":
			childBackend()
			return
		}
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "\nstress: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var opts options
	var only, rates string
	flag.StringVar(&only, "run", "", "comma-separated scenarios to run (default all)")
	flag.StringVar(&rates, "rates", "500,1000,2000,4000,8000", "ramp request rates per second")
	flag.DurationVar(&opts.step, "step", 3*time.Second, "duration of each load step")
	flag.IntVar(&opts.conns, "conns", 128, "concurrent load workers")
	flag.IntVar(&opts.sockets, "websockets", 2000, "open WebSockets")
	flag.IntVar(&opts.slow, "slow", 1000, "concurrent slow requests or uploads")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: stress [flags]\n\nScenarios:")
		for _, s := range scenarios {
			fmt.Fprintf(flag.CommandLine.Output(), "  %-13s %s\n", s.name, s.desc)
		}
		fmt.Fprintln(flag.CommandLine.Output(), "\nFlags:")
		flag.PrintDefaults()
	}
	flag.Parse()

	for r := range strings.SplitSeq(rates, ",") {
		var n int
		if _, err := fmt.Sscan(r, &n); err != nil || n < 1 {
			return fmt.Errorf("invalid rate %q", r)
		}
		opts.rates = append(opts.rates, n)
	}
	if opts.step <= 0 || opts.conns < 1 || opts.sockets < 1 || opts.slow < 1 {
		return errors.New("-step, -conns, -websockets and -slow must be positive")
	}
	selected, err := selectScenarios(only)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	e, err := startEnv(ctx)
	if err != nil {
		return err
	}
	defer e.stop()

	var failed []string
	for _, s := range selected {
		fmt.Printf("\n== %s: %s\n", s.name, s.desc)
		err := s.run(ctx, e, opts)
		if ctx.Err() != nil {
			return errors.New("interrupted")
		}
		if err != nil {
			failed = append(failed, s.name)
			fmt.Printf("   FAIL: %v\n", err)
		} else {
			fmt.Println("   ok")
		}
	}
	if len(failed) > 0 {
		e.keepLog = true
		return fmt.Errorf("failed: %s (proxy log: %s)", strings.Join(failed, ", "), e.logPath)
	}
	return nil
}

func selectScenarios(only string) ([]scenario, error) {
	if only == "" {
		return scenarios, nil
	}
	want := make(map[string]bool)
	for name := range strings.SplitSeq(only, ",") {
		want[strings.TrimSpace(name)] = true
	}
	var out []scenario
	for _, s := range scenarios {
		if want[s.name] {
			out = append(out, s)
			delete(want, s.name)
		}
	}
	for name := range want {
		return nil, fmt.Errorf("unknown scenario %q", name)
	}
	return out, nil
}
