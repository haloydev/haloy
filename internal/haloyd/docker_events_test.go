package haloyd

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/haloydev/haloy/internal/config"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

type eventTransport func(*http.Request) (*http.Response, error)

func (f eventTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDockerEventsReconnectAndUseLabelsOfRemovedContainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var subscriptions int
		transport := eventTransport(func(r *http.Request) (*http.Response, error) {
			status, body := http.StatusOK, ""
			switch r.URL.Path {
			case "/v1.45/events":
				var filters client.Filters
				if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil ||
					!filters["type"]["container"] || !filters["label"][config.LabelAppName] {
					t.Error("expected events for Haloy-managed containers")
				}
				subscriptions++
				// Disconnect the first stream before it delivers any events.
				if subscriptions == 2 {
					body = `{"Action":"die","Actor":{"ID":"gone","Attributes":{"dev.haloy.appName":"web","dev.haloy.deployment-id":"one"}}}`
				}
			case "/v1.45/containers/gone/json":
				status = http.StatusNotFound
				body = `{"message":"container removed"}`
			default:
				t.Errorf("unexpected request %s", r.URL)
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})
		cli, err := client.New(client.WithAPIVersion("1.45"), client.WithHTTPClient(&http.Client{Transport: transport}))
		require.NoError(t, err)
		defer cli.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events := make(chan ContainerEvent, 1)
		errs := make(chan error, 2)
		resync := make(chan struct{}, 1)
		go listenForDockerEvents(ctx, cli, events, errs, resync, slog.Default())
		synctest.Wait()
		require.Len(t, errs, 1)
		require.ErrorIs(t, <-errs, io.EOF)
		require.Empty(t, resync)
		time.Sleep(eventsReconnectDelay)
		synctest.Wait()
		require.Equal(t, 2, subscriptions)
		require.Len(t, resync, 1)
		require.Len(t, events, 1)
		event := <-events
		require.Equal(t, "web", event.Labels.AppName)
		require.Equal(t, "one", event.Labels.DeploymentID)
	})
}
