package proxy

import (
	"io"
	"net/http"
	"strings"
)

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

// WebSocket tunnels must close both ways when either peer disconnects.
// Hide the backend's CloseWrite so ReverseProxy won't wait indefinitely
// for an idle backend after the client has gone away.
func closeWebSocketOnDisconnect(res *http.Response) error {
	if res.StatusCode == http.StatusSwitchingProtocols && strings.EqualFold(res.Header.Get("Upgrade"), "websocket") {
		if conn, ok := res.Body.(io.ReadWriteCloser); ok {
			res.Body = struct{ io.ReadWriteCloser }{conn}
		}
	}
	return nil
}
