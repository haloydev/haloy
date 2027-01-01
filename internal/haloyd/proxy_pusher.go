package haloyd

import (
	"context"

	"github.com/haloydev/haloy/internal/proxywire"
)

// ProxyPusher delivers routing snapshots to the proxy.
type ProxyPusher interface {
	Push(ctx context.Context, snap *proxywire.Snapshot) error
}
