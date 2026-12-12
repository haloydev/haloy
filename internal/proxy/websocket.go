package proxy

import (
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// setForwardedHeaders replaces any client-supplied forwarding headers with
// trusted values, mirroring httputil.ReverseProxy's Rewrite + SetXForwarded
// behavior for requests that bypass the reverse proxy.
func setForwardedHeaders(r *http.Request) {
	r.Header.Del("Forwarded")
	r.Header.Del("X-Forwarded-For")
	r.Header.Del("X-Forwarded-Host")
	r.Header.Del("X-Forwarded-Proto")
	r.Header.Del("X-Real-IP")

	if clientIP, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		r.Header.Set("X-Forwarded-For", clientIP)
	}
	r.Header.Set("X-Forwarded-Host", r.Host)
	if r.TLS != nil {
		r.Header.Set("X-Forwarded-Proto", "https")
	} else {
		r.Header.Set("X-Forwarded-Proto", "http")
	}
}

// isWebSocketUpgrade checks if the request is a WebSocket upgrade request.
func isWebSocketUpgrade(r *http.Request) bool {
	upgrades := r.Header["Upgrade"]
	if len(upgrades) == 0 || !strings.EqualFold(upgrades[0], "websocket") {
		return false
	}
	for _, conn := range r.Header["Connection"] {
		for token := range strings.SplitSeq(conn, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// handleWebSocket handles WebSocket upgrade requests by hijacking the connection
// and creating a bidirectional tunnel to the backend.
func (p *Proxy) handleWebSocket(w http.ResponseWriter, r *http.Request, route *Route, startTime time.Time) {
	if len(route.Backends) == 0 {
		p.logRequest(r, http.StatusBadGateway, time.Since(startTime))
		p.serveErrorPage(w, http.StatusBadGateway, "No backends available")
		return
	}

	backend := route.nextBackend()
	backendAddr := net.JoinHostPort(backend.IP, backend.Port)

	backendConn, err := net.DialTimeout("tcp", backendAddr, 10*time.Second)
	if err != nil {
		p.logger.Error("WebSocket: failed to connect to backend",
			"backend", backendAddr,
			"error", err)
		p.logRequest(r, http.StatusBadGateway, time.Since(startTime))
		p.serveErrorPage(w, http.StatusBadGateway, "Backend unavailable")
		return
	}
	defer backendConn.Close()

	// Hijack the client connection
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		p.logger.Error("WebSocket: hijacking not supported")
		p.logRequest(r, http.StatusInternalServerError, time.Since(startTime))
		http.Error(w, "WebSocket not supported", http.StatusInternalServerError)
		return
	}

	clientConn, clientBuf, err := hijacker.Hijack()
	if err != nil {
		p.logger.Error("WebSocket: failed to hijack connection", "error", err)
		p.logRequest(r, http.StatusInternalServerError, time.Since(startTime))
		return
	}
	defer clientConn.Close()

	// Register the tunnel so Shutdown can drain it; hijacked connections are
	// invisible to http.Server.Shutdown.
	if !p.trackHijacked(clientConn, backendConn) {
		return
	}
	defer p.untrackHijacked(clientConn, backendConn)

	setForwardedHeaders(r)

	// Forward the original HTTP request to the backend to initiate the WebSocket handshake
	if err := r.Write(backendConn); err != nil {
		p.logger.Error("WebSocket: failed to forward request to backend", "error", err)
		return
	}

	p.logRequest(r, http.StatusSwitchingProtocols, time.Since(startTime))

	// When either direction ends, close both sockets to unblock the other
	// copy even if its peer stays idle.
	closeTunnel := sync.OnceFunc(func() {
		_ = backendConn.Close()
		_ = clientConn.Close()
	})

	// TCPConn's ReadFrom and WriteTo bypass any buffer passed to io.CopyBuffer.
	var wg sync.WaitGroup

	// Client -> Backend
	wg.Go(func() {
		defer closeTunnel()

		// First drain any buffered data from the hijacked connection
		if n := clientBuf.Reader.Buffered(); n > 0 {
			if _, err := io.CopyN(backendConn, clientBuf, int64(n)); err != nil {
				return
			}
		}
		io.Copy(backendConn, clientConn)
	})

	// Backend -> Client
	wg.Go(func() {
		defer closeTunnel()
		io.Copy(clientConn, backendConn)
	})

	wg.Wait()
}
