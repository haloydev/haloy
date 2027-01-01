package proxy

import (
	"io"
	"net/http"
	"strings"
)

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

// Hiding CloseWrite makes ReverseProxy close both directions on disconnect. Otherwise
// it can wait indefinitely for an idle backend.
func closeWebSocketOnDisconnect(res *http.Response) error {
	if res.StatusCode == http.StatusSwitchingProtocols && strings.EqualFold(res.Header.Get("Upgrade"), "websocket") {
		if conn, ok := res.Body.(io.ReadWriteCloser); ok {
			res.Body = struct{ io.ReadWriteCloser }{conn}
		}
	}
	return nil
}
