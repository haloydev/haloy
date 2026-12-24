package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/haloyproxy"
	"github.com/haloydev/haloy/internal/proxyclient"
	"github.com/haloydev/haloy/internal/proxywire"
)

const (
	appHost     = "app.test"
	smallBody   = 256
	backendsNum = 2
)

// env is a running proxy with two live backends and one dead one.
type env struct {
	dir       string
	logPath   string
	keepLog   bool
	httpsAddr string
	control   *proxyclient.Client
	proxy     *exec.Cmd
	proxyDone chan error
	backend   *exec.Cmd
	live      [backendsNum]proxywire.Backend
	dead      proxywire.Backend
}

func startEnv(ctx context.Context) (_ *env, err error) {
	// The unix socket path must stay under ~104 bytes, so keep this short.
	dir, err := os.MkdirTemp("", "haloy-stress")
	if err != nil {
		return nil, err
	}
	e := &env{dir: dir, logPath: filepath.Join(dir, "proxy.log")}
	defer func() {
		if err != nil {
			e.stop()
		}
	}()

	if err := writeCert(filepath.Join(dir, constants.CertStorageDir)); err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}

	e.backend = exec.Command(exe, "child-backend")
	e.backend.Stderr = os.Stderr
	out, err := e.backend.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := startChild(e.backend); err != nil {
		return nil, err
	}
	lines := bufio.NewScanner(out)
	for i := range e.live {
		if !lines.Scan() {
			return nil, errors.New("backend did not start")
		}
		if e.live[i], err = parseBackend(lines.Text()); err != nil {
			return nil, err
		}
	}

	addrs, err := freeAddrs(3)
	if err != nil {
		return nil, err
	}
	if e.dead, err = parseBackend(addrs[2]); err != nil {
		return nil, err
	}
	e.httpsAddr = addrs[1]

	// Log to a file so the cost of synchronous request logging is included.
	logFile, err := os.Create(e.logPath)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	e.proxy = exec.Command(exe, "child-proxy", addrs[0], addrs[1])
	e.proxy.Env = append(os.Environ(), constants.EnvVarDataDir+"="+dir)
	e.proxy.Stdout, e.proxy.Stderr = logFile, logFile
	if err := startChild(e.proxy); err != nil {
		return nil, err
	}
	e.proxyDone = make(chan error, 1)
	go func() { e.proxyDone <- e.proxy.Wait() }()

	e.control = proxyclient.New(dir, slog.New(slog.DiscardHandler))
	if err := e.control.WaitReady(ctx, 10*time.Second); err != nil {
		log, _ := os.ReadFile(e.logPath)
		return nil, fmt.Errorf("%w\n%s", err, log)
	}
	if err := e.push(ctx, e.live[0]); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *env) push(ctx context.Context, backends ...proxywire.Backend) error {
	return e.control.Push(ctx, &proxywire.Snapshot{
		SchemaVersion: proxywire.SchemaVersion,
		GeneratedAt:   time.Now().UTC(),
		Routes:        []proxywire.Route{{Canonical: appHost, Backends: backends}},
	})
}

func (e *env) stop() {
	for _, cmd := range []*exec.Cmd{e.proxy, e.backend} {
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	if !e.keepLog {
		os.RemoveAll(e.dir)
	}
}

func (e *env) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, e.httpsAddr)
}

func (e *env) dialTLS(ctx context.Context) (net.Conn, error) {
	raw, err := e.dial(ctx, "tcp", "")
	if err != nil {
		return nil, err
	}
	conn := tls.Client(raw, &tls.Config{ServerName: appHost, InsecureSkipVerify: true})
	if err := conn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return conn, nil
}

// usage is a point-in-time view of the proxy process. It needs /proc, so the
// values are zero outside Linux.
type usage struct {
	rssMB int
	fds   int
	cpu   time.Duration
}

func (u usage) String() string {
	if u.fds == 0 {
		return "proxy usage unavailable"
	}
	return fmt.Sprintf("proxy: %d MB RSS, %d fds", u.rssMB, u.fds)
}

func (e *env) usage() usage {
	var u usage
	proc := fmt.Sprintf("/proc/%d/", e.proxy.Process.Pid)
	if entries, err := os.ReadDir(proc + "fd"); err == nil {
		u.fds = len(entries)
	}
	if data, err := os.ReadFile(proc + "status"); err == nil {
		for line := range strings.Lines(string(data)) {
			if f := strings.Fields(line); len(f) > 1 && f[0] == "VmRSS:" {
				kb, _ := strconv.Atoi(f[1])
				u.rssMB = kb / 1024
			}
		}
	}
	if data, err := os.ReadFile(proc + "stat"); err == nil {
		// Fields after the parenthesised name; utime and stime are the 12th
		// and 13th, in clock ticks of 10ms.
		_, rest, _ := strings.Cut(string(data), ") ")
		if f := strings.Fields(rest); len(f) > 12 {
			user, _ := strconv.Atoi(f[11])
			sys, _ := strconv.Atoi(f[12])
			u.cpu = time.Duration(user+sys) * 10 * time.Millisecond
		}
	}
	return u
}

// checkReleased waits for the proxy to close the sockets a scenario opened.
// Pooled idle backend connections legitimately stay open.
func (e *env) checkReleased(ctx context.Context, before usage) error {
	const pooledPerBackend = 128
	limit := before.fds + backendsNum*pooledPerBackend + 32
	var now usage
	for range 50 {
		if now = e.usage(); now.fds <= limit {
			fmt.Printf("   after close  %s\n", now)
			return nil
		}
		if err := sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("sockets not released after 5s: %d fds, expected at most %d", now.fds, limit)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// startChild starts cmd with a stdin pipe the child watches, so children exit
// even if this process is killed.
func startChild(cmd *exec.Cmd) error {
	if _, err := cmd.StdinPipe(); err != nil {
		return err
	}
	return cmd.Start()
}

func exitWithParent() {
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(1)
	}()
}

func childProxy(args []string) {
	exitWithParent()
	if err := haloyproxy.RunOn(false, args[0], args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func childBackend() {
	exitWithParent()
	mux := http.NewServeMux()
	small := make([]byte, smallBody)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(small) })
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		d, _ := time.ParseDuration(r.URL.Query().Get("d"))
		if sleep(r.Context(), d) == nil {
			_, _ = w.Write(small)
		}
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		// The proxy tunnels bytes after the 101, so frames are not needed.
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_, _ = io.Copy(conn, brw)
	})

	errs := make(chan error, backendsNum)
	for range backendsNum {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(ln.Addr())
		go func() { errs <- http.Serve(ln, mux) }()
	}
	fmt.Fprintln(os.Stderr, "stress backend:", <-errs)
	os.Exit(1)
}

func (e *env) terminateProxy() error { return e.proxy.Process.Signal(syscall.SIGTERM) }

func parseBackend(addr string) (proxywire.Backend, error) {
	host, port, err := net.SplitHostPort(addr)
	return proxywire.Backend{IP: host, Port: port}, err
}

// freeAddrs returns distinct loopback addresses with nothing listening.
func freeAddrs(n int) ([]string, error) {
	var addrs []string
	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		defer ln.Close()
		addrs = append(addrs, ln.Addr().String())
	}
	return addrs, nil
}

func writeCert(dir string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: appHost},
		DNSNames:     []string{appHost},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, constants.ModeDirPrivate); err != nil {
		return err
	}
	data := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...)
	return os.WriteFile(filepath.Join(dir, appHost+".pem"), data, constants.ModeFileSecret)
}
