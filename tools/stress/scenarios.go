package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

const probeRate = 200

func runRamp(ctx context.Context, e *env, o options) error {
	for _, proto := range []struct {
		name    string
		http2   bool
		clients int
	}{{"HTTP/1.1", false, 1}, {"HTTP/2", true, 8}} {
		clients := make([]*http.Client, proto.clients)
		for i := range clients {
			clients[i] = e.client(proto.http2, true)
			defer clients[i].CloseIdleConnections()
		}
		request := func(w, _ int) error { return get(ctx, clients[w%len(clients)], "/") }

		// Open the connections first so handshakes don't skew the first step.
		if err := each(o.conns, o.conns, func(i int) error { return request(i, i) }); err != nil {
			return err
		}
		for _, rate := range o.rates {
			before := e.usage()
			res := load(ctx, o.conns, rate, o.step, request)
			after := e.usage()
			var cpu time.Duration
			if n := len(res.latencies); n > 0 {
				cpu = (after.cpu - before.cpu) / time.Duration(n)
			}
			fmt.Printf("   %-8s target %5d  %s  cpu %dµs/req\n", proto.name, rate, res, cpu.Microseconds())
			if err := res.err(); err != nil {
				return err
			}
			if res.unsent > 0 || res.rate() < 0.95*float64(rate) {
				fmt.Printf("   %-8s saturated below %d req/s on this machine\n", proto.name, rate)
				break
			}
		}
	}
	fmt.Printf("   %s\n", e.usage())
	return nil
}

func runHandshake(ctx context.Context, e *env, o options) error {
	c := e.client(false, false)
	res := load(ctx, 32, 0, o.step, func(_, _ int) error { return get(ctx, c, "/") })
	fmt.Printf("   %s\n", res)
	return res.err()
}

func runWebSocket(ctx context.Context, e *env, o options) error {
	before := e.usage()
	conns := make([]net.Conn, o.sockets)
	defer closeAll(conns)

	echo := func(conn net.Conn, r io.Reader) error {
		_ = conn.SetDeadline(time.Now().Add(requestTimeout))
		if _, err := io.WriteString(conn, "ping"); err != nil {
			return err
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(r, buf); err != nil {
			return err
		}
		if string(buf) != "ping" {
			return fmt.Errorf("echo returned %q", buf)
		}
		return nil
	}

	start := time.Now()
	err := each(o.sockets, 64, func(i int) error {
		conn, err := e.dialTLS(ctx)
		if err != nil {
			return fmt.Errorf("socket %d: %w", i, err)
		}
		conns[i] = conn
		_ = conn.SetDeadline(time.Now().Add(requestTimeout))
		if _, err := io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: "+appHost+
			"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
			return fmt.Errorf("socket %d: %w", i, err)
		}
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			return fmt.Errorf("socket %d: %w", i, err)
		}
		if resp.StatusCode != http.StatusSwitchingProtocols {
			return fmt.Errorf("socket %d: status %d", i, resp.StatusCode)
		}
		return echo(conn, br)
	})
	if err != nil {
		return err
	}
	fmt.Printf("   opened %d in %s\n", o.sockets, time.Since(start).Round(time.Millisecond))
	fmt.Printf("   while open   %s\n", e.usage())

	// Every tunnel must still work once all of them are open.
	if err := each(o.sockets, 64, func(i int) error { return echo(conns[i], conns[i]) }); err != nil {
		return fmt.Errorf("open socket stopped working: %w", err)
	}
	closeAll(conns)
	return e.checkReleased(ctx, before)
}

func runSlowBackend(ctx context.Context, e *env, o options) error {
	before := e.usage()
	slow := e.client(false, true)
	done := make(chan error, 1)
	go func() {
		done <- each(o.slow, o.slow, func(int) error { return get(ctx, slow, "/slow?d=5s") })
	}()
	// Give the handshakes time to finish so the probe sees only the pile-up.
	if err := sleep(ctx, 1500*time.Millisecond); err != nil {
		return err
	}
	probeErr := probe(ctx, e, fmt.Sprintf("with %d requests waiting", o.slow))
	slowErr := <-done
	slow.CloseIdleConnections()
	return errors.Join(probeErr, slowErr, e.checkReleased(ctx, before))
}

func runSlowBody(ctx context.Context, e *env, o options) error {
	before := e.usage()
	conns := make([]net.Conn, o.slow)
	defer closeAll(conns)
	if err := each(o.slow, 64, func(i int) error {
		conn, err := e.dialTLS(ctx)
		if err != nil {
			return err
		}
		conns[i] = conn
		_, err = io.WriteString(conn, "POST /echo HTTP/1.1\r\nHost: "+appHost+"\r\nContent-Length: 1000000\r\n\r\nx")
		return err
	}); err != nil {
		return err
	}
	probeErr := probe(ctx, e, fmt.Sprintf("with %d stalled uploads", o.slow))

	var open atomic.Int64
	_ = each(o.slow, o.slow, func(i int) error {
		_ = conns[i].SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		_, err := conns[i].Read(make([]byte, 1))
		if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
			open.Add(1)
		}
		return nil
	})
	fmt.Printf("   %d of %d stalled uploads still held open (the proxy drops them after 60s without data)\n", open.Load(), o.slow)
	closeAll(conns)
	return errors.Join(probeErr, e.checkReleased(ctx, before))
}

func runChurn(ctx context.Context, e *env, o options) error {
	a, b := e.live[0], e.live[1]
	c := e.client(false, true)
	defer c.CloseIdleConnections()
	// Open the connections first so handshakes don't skew the latencies.
	if err := each(o.conns, o.conns, func(int) error { return get(ctx, c, "/") }); err != nil {
		return err
	}

	stop := make(chan struct{})
	pushed := make(chan error, 1)
	var pushes int
	go func() {
		pushed <- func() error {
			for ; ; pushes++ {
				select {
				case <-stop:
					return nil
				default:
				}
				var err error
				switch pushes % 5 {
				case 0:
					err = e.push(ctx, a)
				case 1:
					err = e.push(ctx, a, b)
				case 2:
					err = e.push(ctx, e.dead, b)
				case 3:
					err = e.push(ctx, b)
				case 4:
					err = errors.Join(e.push(ctx, a, e.dead), e.control.ReloadCerts(ctx))
				}
				if err != nil {
					return fmt.Errorf("config push %d: %w", pushes, err)
				}
				if err := sleep(ctx, 50*time.Millisecond); err != nil {
					return err
				}
			}
		}()
	}()

	body := bytes.Repeat([]byte("haloy"), 1000)
	res := load(ctx, o.conns, 1000, 2*o.step, func(_, n int) error {
		if n%4 == 0 {
			return post(ctx, c, body)
		}
		return get(ctx, c, "/")
	})
	close(stop)
	pushErr := <-pushed
	fmt.Printf("   %s  (%d config pushes)\n", res, pushes)
	return errors.Join(res.err(), pushErr, e.push(ctx, a))
}

func runDrain(ctx context.Context, e *env, _ options) error {
	const inFlight = 100
	c := e.client(false, true)
	done := make(chan error, 1)
	go func() {
		done <- each(inFlight, inFlight, func(int) error { return get(ctx, c, "/slow?d=2s") })
	}()
	if err := sleep(ctx, time.Second); err != nil {
		return err
	}
	start := time.Now()
	if err := e.terminateProxy(); err != nil {
		return err
	}
	reqErr := <-done
	c.CloseIdleConnections()
	select {
	case err := <-e.proxyDone:
		if err != nil {
			return errors.Join(reqErr, fmt.Errorf("proxy exit: %w", err))
		}
	case <-time.After(35 * time.Second):
		return errors.Join(reqErr, errors.New("proxy did not exit within 35s of SIGTERM"))
	}
	fmt.Printf("   proxy exited %s after SIGTERM with %d requests in flight\n",
		time.Since(start).Round(time.Millisecond), inFlight)
	return reqErr
}

// probe measures normal traffic while a scenario holds the proxy under
// pressure.
func probe(ctx context.Context, e *env, label string) error {
	c := e.client(false, true)
	defer c.CloseIdleConnections()
	res := load(ctx, 16, probeRate, 2*time.Second, func(_, _ int) error { return get(ctx, c, "/") })
	fmt.Printf("   normal traffic %s: %s\n", label, res)
	fmt.Printf("   under load   %s\n", e.usage())
	if err := res.err(); err != nil {
		return fmt.Errorf("normal traffic: %w", err)
	}
	return nil
}

func closeAll(conns []net.Conn) {
	for _, c := range conns {
		if c != nil {
			c.Close()
		}
	}
}
