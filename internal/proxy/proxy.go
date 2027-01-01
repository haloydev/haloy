package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/helpers"
)

type Backend struct {
	IP   string
	Port string
}

type Route struct {
	Canonical string
	Aliases   []string
	Backends  []Backend

	// Client authentication applies to both the canonical host and aliases.
	clientCAs  *x509.CertPool
	cloudflare bool

	// next holds the round-robin backend index for this route.
	next atomic.Uint32
}

func (r *Route) nextBackendIndex() int {
	if len(r.Backends) == 1 {
		return 0
	}
	index := r.next.Add(1) - 1
	return int(index) % len(r.Backends)
}

// Config is an immutable routing snapshot. Its zero value routes nothing.
type Config struct {
	// routes maps canonical domains (lowercase) to their route configurations.
	routes map[string]*Route
	// hosts is a flat lookup index mapping every canonical domain and alias
	// (lowercase) to its route.
	hosts     map[string]*Route
	apiDomain string
	// apiBackend is the control plane's API listener; the zero value means no
	// control plane is reachable and API traffic is answered with 503.
	apiBackend Backend
}

// FindRoute returns the route for the given host (canonical or alias), or nil.
func (c *Config) FindRoute(host string) *Route {
	return c.hosts[strings.ToLower(host)]
}

func (c *Config) findRouteLower(host string) *Route {
	return c.hosts[host]
}

// APIDomain returns the domain for the haloy API (lowercase).
func (c *Config) APIDomain() string {
	return c.apiDomain
}

// APIBackend returns the control plane's API listener address and whether one
// is configured.
func (c *Config) APIBackend() (Backend, bool) {
	return c.apiBackend, c.apiBackend != Backend{}
}

// RouteCount returns the number of routes (canonical domains).
func (c *Config) RouteCount() int {
	return len(c.routes)
}

// IsKnownHost reports whether the host is a routed domain (canonical or alias)
// or the API domain.
func (c *Config) IsKnownHost(host string) bool {
	host = strings.ToLower(host)
	if host == "" {
		return false
	}
	if c.apiDomain != "" && host == c.apiDomain {
		return true
	}
	_, ok := c.hosts[host]
	return ok
}

// ResolveCanonical resolves a domain (canonical or alias) to its canonical domain.
func (c *Config) ResolveCanonical(domain string) (string, bool) {
	if route := c.FindRoute(domain); route != nil {
		return route.Canonical, true
	}
	return "", false
}

// compiledBackend caches the pre-built ReverseProxy and formatted host:port
// for a single backend so requests do not allocate proxy structs or closures.
type compiledBackend struct {
	addr  string
	proxy *httputil.ReverseProxy
}

type compiledRoute struct {
	route     *Route
	backends  []compiledBackend
	clientTLS *tls.Config
}

// compiledConfig mirrors a Config snapshot with pre-built ReverseProxy
// instances bound to a specific Proxy's transports and pools.
type compiledConfig struct {
	hosts      map[string]*compiledRoute
	apiDomain  string
	apiBackend *compiledBackend
}

// proxyAttemptWriter wraps an http.ResponseWriter so a shared ReverseProxy can
// log requests and coordinate dial failover without per-request closures or
// context allocations.
type proxyAttemptWriter struct {
	w         http.ResponseWriter
	proxy     *Proxy
	req       *http.Request
	body      *proxiedBody
	startTime time.Time
	canRetry  bool
	retryErr  error
	logged    bool
}

func (pw *proxyAttemptWriter) Header() http.Header {
	return pw.w.Header()
}

func (pw *proxyAttemptWriter) WriteHeader(statusCode int) {
	if statusCode >= 200 && !pw.logged {
		pw.logged = true
		pw.proxy.logRequest(pw.req, statusCode, time.Since(pw.startTime))
	}
	// HTTP/2 clients may keep a request stream open while they read the
	// response, so an idle body is no longer a stalled upload.
	if statusCode >= 200 && pw.body != nil && pw.req.ProtoMajor >= 2 {
		pw.body.disableTimeout()
	}
	pw.w.WriteHeader(statusCode)
}

func (pw *proxyAttemptWriter) Write(b []byte) (int, error) {
	if !pw.logged {
		pw.logged = true
		pw.proxy.logRequest(pw.req, http.StatusOK, time.Since(pw.startTime))
	}
	return pw.w.Write(b)
}

func (pw *proxyAttemptWriter) Unwrap() http.ResponseWriter {
	return pw.w
}

func (pw *proxyAttemptWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(pw.w).Hijack()
	if err == nil && !pw.logged {
		pw.logged = true
		pw.proxy.logRequest(pw.req, http.StatusSwitchingProtocols, time.Since(pw.startTime))
	}
	return conn, brw, err
}

// Proxy is an HTTP reverse proxy with TLS termination and host-based routing.
type Proxy struct {
	config     atomic.Pointer[Config]
	compiled   atomic.Pointer[compiledConfig]
	certLoader CertLoader
	logger     *slog.Logger

	httpServer  *http.Server
	httpsServer *http.Server

	// fatalCh receives listener errors that occur after Start returned.
	fatalCh chan error

	// transport carries application and ACME traffic. Its response header
	// timeout is short so a stalled app backend fails fast.
	transport *http.Transport

	// apiTransport allows time for Docker to load images before responding.
	apiTransport *http.Transport

	acmeProxy *httputil.ReverseProxy

	bufferPool *bufferPool

	attemptWriterPool sync.Pool

	bodyIdleTimeout time.Duration

	shutdownMu sync.Mutex
	isShutdown bool

	// Active hijacked connections, tracked so Shutdown can drain WebSockets
	// and control-plane TCP tunnels.
	hijackMu     sync.Mutex
	hijackConns  map[net.Conn]struct{}
	hijackWg     sync.WaitGroup
	hijackGroups int
}

type CertLoader interface {
	GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error)
}

const (
	// appResponseHeaderTimeout bounds how long an application backend may take
	// to start responding. Backends stream after the header, so this does not
	// limit response length.
	appResponseHeaderTimeout = 60 * time.Second

	// apiResponseHeaderTimeout exceeds the API's imageLoadTimeout so the proxy doesn't
	// return 503 while Docker is still loading an image.
	apiResponseHeaderTimeout = 15 * time.Minute
)

// newBackendTransport pools HTTP/1.1 connections for loopback and container backends.
// High idle limits reduce redials between bursts. Disabling automatic gzip negotiation
// preserves the client's encoding preferences and the backend's response.
func newBackendTransport(responseHeaderTimeout time.Duration) *http.Transport {
	return &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   128,
		ReadBufferSize:        32 * 1024,
		WriteBufferSize:       32 * 1024,
		DisableCompression:    true,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func New(logger *slog.Logger, certLoader CertLoader) *Proxy {
	p := &Proxy{
		logger:          logger,
		certLoader:      certLoader,
		fatalCh:         make(chan error, 2),
		transport:       newBackendTransport(appResponseHeaderTimeout),
		apiTransport:    newBackendTransport(apiResponseHeaderTimeout),
		bufferPool:      newBufferPool(),
		hijackConns:     make(map[net.Conn]struct{}),
		bodyIdleTimeout: requestBodyIdleTimeout,
		attemptWriterPool: sync.Pool{
			New: func() any {
				return &proxyAttemptWriter{}
			},
		},
	}

	acmeTargetURL := &url.URL{
		Scheme: "http",
		Host:   "127.0.0.1:" + constants.CertificatesHTTPProviderPort,
	}
	p.acmeProxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(acmeTargetURL)
			pr.Out.Header.Del("X-Real-IP")
			pr.Out.Host = pr.In.Host
		},
		Transport: p.transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// A missing challenge is normal outside certificate issuance.
			http.Error(w, "ACME challenge not found", http.StatusNotFound)
		},
	}

	emptyCfg := &Config{
		routes: make(map[string]*Route),
		hosts:  make(map[string]*Route),
	}
	p.config.Store(emptyCfg)
	p.compiled.Store(&compiledConfig{
		hosts: make(map[string]*compiledRoute),
	})

	return p
}

func (p *Proxy) newAppBackendProxy(backend Backend, cloudflare bool) compiledBackend {
	backendAddr := net.JoinHostPort(backend.IP, backend.Port)
	targetURL := &url.URL{
		Scheme: "http",
		Host:   backendAddr,
	}
	return compiledBackend{
		addr: backendAddr,
		proxy: &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(targetURL)
				if cloudflare {
					stripVisitorHeaders(pr.Out.Header)
					stripVisitorHeaders(pr.Out.Trailer)
				} else {
					pr.Out.Header.Del("X-Real-IP")
				}
				pr.SetXForwarded()
				if cloudflare {
					// The handler has verified and normalized this value.
					pr.Out.Header.Set("X-Forwarded-For", pr.In.Header.Get("CF-Connecting-IP"))
				}
				pr.Out.Host = pr.In.Host
			},
			ModifyResponse: closeWebSocketOnDisconnect,
			Transport:      p.transport,
			BufferPool:     p.bufferPool,
			// Backends may flush headers before producing even a fixed-length body.
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, outReq *http.Request, err error) {
				if pw, ok := w.(*proxyAttemptWriter); ok {
					if pw.body.didTimeOut() {
						p.serveBodyTimeout(pw)
						return
					}
					if pw.canRetry && isDialError(err) && pw.req.Context().Err() == nil {
						pw.retryErr = err
						return
					}
					p.logger.Error("Proxy error",
						"host", pw.req.Host,
						"path", pw.req.URL.Path,
						"backend", backendAddr,
						"error", err)
					pw.logged = true
					p.logRequest(pw.req, http.StatusBadGateway, time.Since(pw.startTime))
					p.serveErrorPage(pw.w, http.StatusBadGateway, "Backend unavailable")
					return
				}
				p.logger.Error("Proxy error",
					"host", outReq.Host,
					"path", outReq.URL.Path,
					"backend", backendAddr,
					"error", err)
				p.serveErrorPage(w, http.StatusBadGateway, "Backend unavailable")
			},
		},
	}
}

func (p *Proxy) newAPIBackendProxy(backend Backend) *compiledBackend {
	backendAddr := net.JoinHostPort(backend.IP, backend.Port)
	targetURL := &url.URL{
		Scheme: "http",
		Host:   backendAddr,
	}
	return &compiledBackend{
		addr: backendAddr,
		proxy: &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(targetURL)
				pr.SetXForwarded()
				pr.Out.Header.Del("X-Real-IP")
				pr.Out.Host = pr.In.Host
			},
			Transport:     p.apiTransport,
			BufferPool:    p.bufferPool,
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, outReq *http.Request, err error) {
				if pw, ok := w.(*proxyAttemptWriter); ok {
					if pw.body.didTimeOut() {
						p.serveBodyTimeout(pw)
						return
					}
					p.logger.Error("API proxy error",
						"host", pw.req.Host,
						"path", pw.req.URL.Path,
						"backend", backendAddr,
						"error", err)
					pw.logged = true
					p.logRequest(pw.req, http.StatusServiceUnavailable, time.Since(pw.startTime))
					p.serveErrorPage(pw.w, http.StatusServiceUnavailable, "Control plane unavailable")
					return
				}
				p.logger.Error("API proxy error",
					"host", outReq.Host,
					"path", outReq.URL.Path,
					"backend", backendAddr,
					"error", err)
				p.serveErrorPage(w, http.StatusServiceUnavailable, "Control plane unavailable")
			},
		},
	}
}

func (p *Proxy) compileConfig(cfg *Config) *compiledConfig {
	byRoute := make(map[*Route]*compiledRoute, len(cfg.routes))
	for _, route := range cfg.routes {
		backends := make([]compiledBackend, len(route.Backends))
		for i, b := range route.Backends {
			backends[i] = p.newAppBackendProxy(b, route.cloudflare)
		}
		cr := &compiledRoute{route: route, backends: backends}
		if route.clientCAs != nil {
			cr.clientTLS = p.newTLSConfig(route.clientCAs)
		}
		byRoute[route] = cr
	}

	hosts := make(map[string]*compiledRoute, len(cfg.hosts))
	for host, route := range cfg.hosts {
		hosts[host] = byRoute[route]
	}

	var apiBackend *compiledBackend
	if b, ok := cfg.APIBackend(); ok {
		apiBackend = p.newAPIBackendProxy(b)
	}

	return &compiledConfig{
		hosts:      hosts,
		apiDomain:  cfg.apiDomain,
		apiBackend: apiBackend,
	}
}

// UpdateConfig atomically updates the proxy configuration. If the cert loader
// uses routing information (alias resolution, known-host checks), the new
// snapshot is forwarded to it as well.
func (p *Proxy) UpdateConfig(config *Config) {
	if config == nil {
		return
	}
	p.compiled.Store(p.compileConfig(config))
	p.config.Store(config)
	if ra, ok := p.certLoader.(interface{ SetRouteTable(*Config) }); ok {
		ra.SetRouteTable(config)
	}
	p.logger.Info("Proxy configuration updated",
		"routes", config.RouteCount(),
		"api_domain", config.APIDomain())
}

func (p *Proxy) GetConfig() *Config {
	return p.config.Load()
}

// Start binds the HTTP and HTTPS listeners and starts serving. A bind failure
// is returned immediately; errors after that are delivered on Err().
func (p *Proxy) Start(httpAddr, httpsAddr string) error {
	p.logger.Info("Starting proxy", "http_addr", httpAddr, "https_addr", httpsAddr)

	httpListener, err := net.Listen("tcp", httpAddr)
	if err != nil {
		return fmt.Errorf("HTTP listener: %w", err)
	}

	httpsListener, err := net.Listen("tcp", httpsAddr)
	if err != nil {
		httpListener.Close()
		return fmt.Errorf("HTTPS listener: %w", err)
	}

	p.httpServer = &http.Server{
		Addr:              httpAddr,
		Handler:           p.httpHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	p.httpsServer = &http.Server{
		Addr:              httpsAddr,
		Handler:           p.httpsHandler(),
		TLSConfig:         p.newTLSConfig(nil),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          log.New(&serverErrorWriter{logger: p.logger}, "", 0),
	}

	go func() {
		p.logger.Info("HTTP server listening", "addr", httpAddr)
		if err := p.httpServer.Serve(httpListener); err != nil && err != http.ErrServerClosed {
			p.logger.Error("HTTP server error", "error", err)
			p.fatalCh <- fmt.Errorf("HTTP server: %w", err)
		}
	}()

	go func() {
		p.logger.Info("HTTPS server listening", "addr", httpsAddr)
		if err := p.httpsServer.ServeTLS(httpsListener, "", ""); err != nil && err != http.ErrServerClosed {
			p.logger.Error("HTTPS server error", "error", err)
			p.fatalCh <- fmt.Errorf("HTTPS server: %w", err)
		}
	}()

	return nil
}

// Err reports fatal listener failures after Start succeeds.
func (p *Proxy) Err() <-chan error {
	return p.fatalCh
}

// Shutdown drains both listeners and hijacked tunnels. Tunnels still open when ctx
// expires are force-closed.
func (p *Proxy) Shutdown(ctx context.Context) error {
	p.shutdownMu.Lock()
	if p.isShutdown {
		p.shutdownMu.Unlock()
		return nil
	}
	p.isShutdown = true
	p.shutdownMu.Unlock()

	p.logger.Info("Shutting down proxy...")

	var errs []error

	if p.httpServer != nil {
		if err := p.httpServer.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("HTTP server shutdown: %w", err))
		}
	}

	if p.httpsServer != nil {
		if err := p.httpsServer.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("HTTPS server shutdown: %w", err))
		}
	}

	// http.Server.Shutdown loses track of connections after hijacking.
	hijackDone := make(chan struct{})
	go func() {
		p.hijackWg.Wait()
		close(hijackDone)
	}()

	select {
	case <-hijackDone:
	case <-ctx.Done():
		p.hijackMu.Lock()
		open := p.hijackGroups
		for conn := range p.hijackConns {
			_ = conn.Close()
		}
		p.hijackMu.Unlock()
		<-hijackDone
		errs = append(errs, fmt.Errorf("force-closed %d websocket/tunnel connection group(s): %w", open, ctx.Err()))
	}

	p.transport.CloseIdleConnections()
	p.apiTransport.CloseIdleConnections()

	if len(errs) > 0 {
		return fmt.Errorf("shutdown errors: %v", errs)
	}

	p.logger.Info("Proxy shutdown complete")
	return nil
}

// trackHijacked registers a hijacked connection group's sockets for shutdown
// draining. It returns false if the proxy is already shutting down.
func (p *Proxy) trackHijacked(conns ...net.Conn) bool {
	p.shutdownMu.Lock()
	defer p.shutdownMu.Unlock()
	if p.isShutdown {
		return false
	}
	p.hijackWg.Add(1)
	p.hijackMu.Lock()
	for _, conn := range conns {
		p.hijackConns[conn] = struct{}{}
	}
	p.hijackGroups++
	p.hijackMu.Unlock()
	return true
}

func (p *Proxy) untrackHijacked(conns ...net.Conn) {
	p.hijackMu.Lock()
	for _, conn := range conns {
		delete(p.hijackConns, conn)
	}
	if p.hijackGroups > 0 {
		p.hijackGroups--
	}
	p.hijackMu.Unlock()
	p.hijackWg.Done()
}

// httpHandler handles HTTP requests (port 80).
// It redirects to HTTPS except for ACME challenges and localhost API access.
// For known routes, it redirects directly to the canonical domain.
func (p *Proxy) httpHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.limitUnproxiedBody(w, r)

		if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
			p.handleACMEChallenge(w, r)
			return
		}

		host := extractHost(r.Host)

		// Remote clients can spoof Host, so the peer address matters too.
		if helpers.IsLocalhost(host) && isLoopbackAddr(r.RemoteAddr) {
			p.proxyToAPIBackend(w, r, time.Now())
			return
		}

		targetHost := host

		config := p.config.Load()

		if config.APIDomain() != "" && host == config.APIDomain() {
			targetHost = config.APIDomain()
		} else if route := config.findRouteLower(host); route != nil {
			targetHost = route.Canonical
		}

		httpsURL := &url.URL{
			Scheme:   "https",
			Host:     targetHost,
			Path:     r.URL.Path,
			RawPath:  r.URL.RawPath,
			RawQuery: r.URL.RawQuery,
		}

		http.Redirect(w, r, httpsURL.String(), http.StatusMovedPermanently)
	})
}

func (p *Proxy) httpsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startTime := time.Now()
		p.limitUnproxiedBody(w, r)

		host := extractHost(r.Host)
		cc := p.compiled.Load()
		cr := cc.hosts[host]
		if cr != nil && cr.clientTLS != nil {
			if r.TLS == nil || !strings.EqualFold(r.TLS.ServerName, host) {
				p.logRequest(r, http.StatusMisdirectedRequest, time.Since(startTime))
				http.Error(w, "Misdirected Request", http.StatusMisdirectedRequest)
				return
			}
			verified := verifyClient(r.TLS, cr.route.clientCAs)
			if !verified {
				// The connection may predate this CA policy. Closing it forces a new
				// handshake on retry.
				w.Header().Set("Connection", "close")
			}
			if !verified || (cr.route.cloudflare && !validateCloudflareRequest(r)) {
				p.logRequest(r, http.StatusForbidden, time.Since(startTime))
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
		}

		if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
			p.handleACMEChallenge(w, r)
			return
		}

		if cc.apiDomain != "" && host == cc.apiDomain {
			p.proxyToCompiledAPIBackend(w, r, cc.apiBackend, startTime)
			return
		}

		if cr == nil {
			p.serveErrorPage(w, http.StatusNotFound, "Not Found")
			return
		}

		route := cr.route

		if host != route.Canonical {
			canonicalURL := &url.URL{
				Scheme:   "https",
				Host:     route.Canonical,
				Path:     r.URL.Path,
				RawPath:  r.URL.RawPath,
				RawQuery: r.URL.RawQuery,
			}
			p.logRequest(r, http.StatusMovedPermanently, time.Since(startTime))
			http.Redirect(w, r, canonicalURL.String(), http.StatusMovedPermanently)
			return
		}

		// ReverseProxy validates the 101 response before opening a tunnel.
		if isWebSocketUpgrade(r) {
			w = &trackedUpgradeWriter{ResponseWriter: w, proxy: p}
		}

		if len(cr.backends) == 0 {
			p.logRequest(r, http.StatusBadGateway, time.Since(startTime))
			p.serveErrorPage(w, http.StatusBadGateway, "No healthy backends available for this application")
			return
		}

		p.proxyToCompiledBackend(w, r, cr, startTime)
	})
}

func (p *Proxy) getAttemptWriter(w http.ResponseWriter, r *http.Request, startTime time.Time, canRetry bool) *proxyAttemptWriter {
	pw := p.attemptWriterPool.Get().(*proxyAttemptWriter)
	pw.w = w
	pw.proxy = p
	pw.req = r
	pw.startTime = startTime
	pw.canRetry = canRetry
	pw.retryErr = nil
	pw.logged = false
	return pw
}

func (p *Proxy) putAttemptWriter(pw *proxyAttemptWriter) {
	pw.w = nil
	pw.proxy = nil
	pw.req = nil
	pw.body = nil
	pw.retryErr = nil
	p.attemptWriterPool.Put(pw)
}

// proxyToCompiledBackend retries once on the next backend after a dial failure. No
// request bytes have been sent at that point.
func (p *Proxy) proxyToCompiledBackend(w http.ResponseWriter, r *http.Request, cr *compiledRoute, startTime time.Time) {
	r, body := p.newProxiedBody(w, r)

	route := cr.route
	backends := cr.backends
	maxAttempts := 1
	if len(backends) > 1 {
		maxAttempts = 2

		// Transport and ReverseProxy close the body even on dial failure. The original
		// stream stays open for a possible retry.
		if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
			defer r.Body.Close()
			r = r.WithContext(r.Context())
			r.Body = io.NopCloser(r.Body)
		}
	}

	pw := p.getAttemptWriter(w, r, startTime, maxAttempts > 1)
	pw.body = body
	defer p.putAttemptWriter(pw)

	// Other requests can advance the round-robin counter between attempts.
	startIndex := route.nextBackendIndex()
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		index := (startIndex + attempt - 1) % len(backends)
		cb := &backends[index]

		pw.canRetry = attempt < maxAttempts
		pw.retryErr = nil
		pw.logged = false

		cb.proxy.ServeHTTP(pw, r)
		if pw.retryErr == nil {
			return
		}
		p.logger.Warn("Backend dial failed, retrying with next backend",
			"host", r.Host,
			"backend", cb.addr,
			"error", pw.retryErr)
	}
}

// proxyToAPIBackend returns 503 when the single control-plane backend is unavailable,
// including during upgrades.
func (p *Proxy) proxyToAPIBackend(w http.ResponseWriter, r *http.Request, startTime time.Time) {
	p.proxyToCompiledAPIBackend(w, r, p.compiled.Load().apiBackend, startTime)
}

func (p *Proxy) proxyToCompiledAPIBackend(w http.ResponseWriter, r *http.Request, cb *compiledBackend, startTime time.Time) {
	if cb == nil {
		p.logRequest(r, http.StatusServiceUnavailable, time.Since(startTime))
		p.serveErrorPage(w, http.StatusServiceUnavailable, "Control plane unavailable")
		return
	}

	r, body := p.newProxiedBody(w, r)

	targetWriter := w
	if requestIsTCPUpgrade(r) {
		targetWriter = &trackedUpgradeWriter{ResponseWriter: w, proxy: p}
	}

	pw := p.getAttemptWriter(targetWriter, r, startTime, false)
	pw.body = body
	defer p.putAttemptWriter(pw)

	cb.proxy.ServeHTTP(pw, r)
}

// isDialError reports whether err came from dialing the backend, meaning no
// part of the request was sent.
func isDialError(err error) bool {
	opErr, ok := errors.AsType[*net.OpError](err)
	return ok && opErr.Op == "dial"
}

func (p *Proxy) handleACMEChallenge(w http.ResponseWriter, r *http.Request) {
	p.acmeProxy.ServeHTTP(w, r)
}

func (p *Proxy) serveBodyTimeout(pw *proxyAttemptWriter) {
	pw.logged = true
	p.logRequest(pw.req, http.StatusRequestTimeout, time.Since(pw.startTime))
	p.serveErrorPage(pw.w, http.StatusRequestTimeout, "Request body timed out")
}

func (p *Proxy) serveErrorPage(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(statusCode)
	fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head>
    <title>%d %s</title>
    <style>
        body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
               display: flex; justify-content: center; align-items: center;
               height: 100vh; margin: 0; background: #f5f5f5; }
        .container { text-align: center; }
        h1 { color: #333; font-size: 72px; margin: 0; }
        p { color: #666; font-size: 24px; }
    </style>
</head>
<body>
    <div class="container">
        <h1>%d</h1>
        <p>%s</p>
    </div>
</body>
</html>`, statusCode, message, statusCode, message)
}

func (p *Proxy) logRequest(r *http.Request, statusCode int, duration time.Duration) {
	if !p.logger.Enabled(r.Context(), slog.LevelInfo) {
		return
	}
	p.logger.LogAttrs(
		r.Context(),
		slog.LevelInfo,
		"request",
		slog.String("method", r.Method),
		slog.String("host", r.Host),
		slog.String("path", r.URL.Path),
		slog.Int("status", statusCode),
		slog.Int64("duration_ms", duration.Milliseconds()),
		slog.String("remote_addr", r.RemoteAddr),
		slog.String("user_agent", r.UserAgent()),
	)
}

// extractHost extracts the hostname from a host:port string and lowercases it.
func extractHost(hostPort string) string {
	host := hostPort
	if strings.IndexByte(hostPort, ':') != -1 {
		if h, _, err := net.SplitHostPort(hostPort); err == nil {
			host = h
		}
	}
	return strings.ToLower(host)
}

func isLoopbackAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
