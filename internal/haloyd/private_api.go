package haloyd

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"
)

const privateAPIRetryDelay = 5 * time.Second

// servePrivateAPI serves the API on addr until ctx is cancelled or the API
// server shuts down. The address usually belongs to a VPN interface that may
// come up after haloyd, so failures are retried and never stop haloyd.
func servePrivateAPI(ctx context.Context, serve func(net.Listener) error, addr string, retryDelay time.Duration, logger *slog.Logger) {
	var listenConfig net.ListenConfig
	warned := false
	for {
		listener, err := listenConfig.Listen(ctx, "tcp", addr)
		if err == nil {
			logger.Info("API listening on private address", "addr", addr)
			warned = false
			err = serve(listener)
		}
		if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
			return
		}
		if !warned {
			logger.Warn("API is not available on the private address, retrying in the background. "+
				"Check that the VPN interface is up and that api.listen matches its address.",
				"addr", addr, "error", err)
			warned = true
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(retryDelay):
		}
	}
}
