package haloyd

import (
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/haloydev/haloy/internal/config"
)

func testEvent(action events.Action, deploymentID string) ContainerEvent {
	return ContainerEvent{
		Event: events.Message{Action: action},
		Labels: &config.ContainerLabels{
			AppName:      "test-app",
			DeploymentID: deploymentID,
		},
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestAppDebouncerMergesEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := make(chan debouncedAppEvent, 1)
		d := newAppDebouncer(50*time.Millisecond, time.Second, output, discardLogger())
		defer d.stop()

		d.captureEvent("test-app", testEvent(events.ActionDie, "01aaa"))
		d.captureEvent("test-app", testEvent(events.ActionStart, "01bbb"))

		time.Sleep(50 * time.Millisecond)
		synctest.Wait()

		select {
		case de := <-output:
			if de.DeploymentID != "01bbb" {
				t.Errorf("expected latest deployment ID 01bbb, got %s", de.DeploymentID)
			}
			if !de.CapturedStartEvent {
				t.Error("expected CapturedStartEvent to be true")
			}
			if de.AppName != "test-app" {
				t.Errorf("expected app name test-app, got %s", de.AppName)
			}
		default:
			t.Fatal("expected debounced event after delay")
		}
	})
}

// TestAppDebouncerMaxWait verifies that a steady stream of events (e.g. a
// crash-looping container) cannot postpone the debounced event forever.
func TestAppDebouncerMaxWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := make(chan debouncedAppEvent, 1)
		d := newAppDebouncer(50*time.Millisecond, 250*time.Millisecond, output, discardLogger())
		defer d.stop()

		stopSending := make(chan struct{})
		var senderWg sync.WaitGroup
		defer func() {
			close(stopSending)
			senderWg.Wait()
		}()
		senderWg.Go(func() {
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopSending:
					return
				case <-ticker.C:
					d.captureEvent("test-app", testEvent(events.ActionDie, "01aaa"))
				}
			}
		})

		d.captureEvent("test-app", testEvent(events.ActionDie, "01aaa"))

		select {
		case <-output:
			// Fired despite events arriving faster than the debounce delay.
		case <-time.After(time.Second):
			t.Fatal("debounced event never fired while events kept arriving")
		}
	})
}

// TestAppDebouncerNoDeadlock verifies that a signalDone blocked on an
// undrained output channel does not hold the mutex, so captureEvent stays
// non-blocking.
func TestAppDebouncerNoDeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := make(chan debouncedAppEvent) // unbuffered, never drained
		d := newAppDebouncer(10*time.Millisecond, time.Second, output, discardLogger())
		defer d.stop()

		d.captureEvent("app-a", testEvent(events.ActionDie, "01aaa"))

		// Advance past the debounce delay and wait until signalDone is durably
		// blocked trying to send on the unbuffered output channel.
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()

		d.captureEvent("app-b", testEvent(events.ActionDie, "01bbb"))
	})
}

func TestStartMustBelongToSelectedDeployment(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []ContainerEvent
		want   bool
	}{
		{"stop only", []ContainerEvent{testEvent(events.ActionStop, "002")}, false},
		{"older start", []ContainerEvent{testEvent(events.ActionStart, "001"), testEvent(events.ActionStop, "002")}, false},
		{"same id later start", []ContainerEvent{testEvent(events.ActionStop, "002"), testEvent(events.ActionStart, "002")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := make(chan debouncedAppEvent, 1)
			d := newAppDebouncer(time.Hour, time.Hour, output, discardLogger())
			defer d.stop()
			for _, e := range tc.events {
				d.capturedEvents["test-app"] = append(d.capturedEvents["test-app"], e)
			}
			d.signalDone("test-app")
			if got := (<-output).StartedSelected; got != tc.want {
				t.Errorf("StartedSelected = %v", got)
			}
		})
	}
}
