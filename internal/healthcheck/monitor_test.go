package healthcheck

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, message string) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		synctest.Wait()
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal(message)
}

func newTestMonitor(
	t *testing.T,
	cfg Config,
	provider TargetProvider,
	updater ConfigUpdater,
	handler http.HandlerFunc,
) (*HealthMonitor, func()) {
	t.Helper()
	monitor := NewHealthMonitor(cfg, provider, updater, newTestLogger())
	if handler == nil {
		return monitor, func() {}
	}
	server := httptest.NewTestServer(t, handler)
	monitor.checker = newHTTPCheckerWithClient(server.Client(), cfg.Timeout)
	return monitor, server.Close
}

// mockTargetProvider implements TargetProvider for testing.
type mockTargetProvider struct {
	mu      sync.Mutex
	targets []Target
}

func (m *mockTargetProvider) GetHealthCheckTargets() []Target {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.targets
}

func (m *mockTargetProvider) SetTargets(targets []Target) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.targets = targets
}

// mockConfigUpdater implements ConfigUpdater for testing.
type mockConfigUpdater struct {
	mu             sync.Mutex
	calls          int
	lastUnhealthy  []Target
	onHealthChange func([]Target)
}

func (m *mockConfigUpdater) OnHealthChange(excluded []Target) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	m.lastUnhealthy = excluded
	if m.onHealthChange != nil {
		m.onHealthChange(excluded)
	}
}

func (m *mockConfigUpdater) GetCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *mockConfigUpdater) GetLastUnhealthy() []Target {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastUnhealthy
}

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError}))
}

func TestHealthMonitor_StartStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := Config{
			Enabled:  true,
			Interval: 100 * time.Millisecond,
			Fall:     1,
			Rise:     1,
			Timeout:  1 * time.Second,
		}

		monitor, closeServer := newTestMonitor(t, config, &mockTargetProvider{}, &mockConfigUpdater{}, nil)
		defer closeServer()

		// Start should work
		monitor.Start()

		// Double start should be no-op
		monitor.Start()

		// Stop should work
		monitor.Stop()

		// Double stop should be no-op
		monitor.Stop()
	})
}

func TestHealthMonitor_DetectsUnhealthy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var healthy atomic.Bool
		healthy.Store(true)

		config := Config{
			Enabled:  true,
			Interval: 30 * time.Millisecond,
			Fall:     2,
			Rise:     1,
			Timeout:  1 * time.Second,
		}

		provider := &mockTargetProvider{
			targets: []Target{
				{ID: "a", AppName: "testapp", IP: "example.com", Port: "80", HealthCheckPath: "/health"},
			},
		}

		stateChanged := make(chan []Target, 10)
		updater := &mockConfigUpdater{
			onHealthChange: func(targets []Target) {
				stateChanged <- targets
			},
		}

		monitor, closeServer := newTestMonitor(t, config, provider, updater, func(w http.ResponseWriter, r *http.Request) {
			if healthy.Load() {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})
		defer closeServer()

		monitor.Start()

		// Make server unhealthy
		healthy.Store(false)

		waitForCondition(t, 2*time.Second, func() bool {
			select {
			case targets := <-stateChanged:
				return len(targets) == 1
			default:
				return false
			}
		}, "OnHealthChange was not called with 1 unhealthy target after backend became unhealthy")

		monitor.Stop()
	})
}

func TestHealthMonitor_DetectsRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var healthy atomic.Bool // Start unhealthy

		config := Config{
			Enabled:  true,
			Interval: 30 * time.Millisecond,
			Fall:     1,
			Rise:     2,
			Timeout:  1 * time.Second,
		}

		provider := &mockTargetProvider{
			targets: []Target{
				{ID: "a", AppName: "testapp", IP: "example.com", Port: "80", HealthCheckPath: "/health"},
			},
		}

		var recoveryDetected atomic.Bool
		updater := &mockConfigUpdater{
			onHealthChange: func(targets []Target) {
				if len(targets) == 0 {
					recoveryDetected.Store(true)
				}
			},
		}

		monitor, closeServer := newTestMonitor(t, config, provider, updater, func(w http.ResponseWriter, r *http.Request) {
			if healthy.Load() {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})
		defer closeServer()

		monitor.Start()

		waitForCondition(t, 2*time.Second, func() bool {
			_, healthyCount, unhealthyCount := monitor.stateTracker.GetStats()
			return healthyCount == 0 && unhealthyCount == 1
		}, "backend did not become unhealthy before recovery phase")

		// Make server healthy
		healthy.Store(true)

		waitForCondition(t, 2*time.Second, func() bool {
			return recoveryDetected.Load()
		}, "recovery was not detected within timeout")

		monitor.Stop()

		if !recoveryDetected.Load() {
			t.Error("Recovery was not detected")
		}
	})
}

func TestHealthMonitor_NoTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := Config{
			Enabled:  true,
			Interval: 50 * time.Millisecond,
			Fall:     1,
			Rise:     1,
			Timeout:  1 * time.Second,
		}

		updater := &mockConfigUpdater{}
		monitor, closeServer := newTestMonitor(t, config, &mockTargetProvider{targets: []Target{}}, updater, nil)
		defer closeServer()

		monitor.Start()

		time.Sleep(120 * time.Millisecond)

		monitor.Stop()

		// Updater should not be called when there are no targets
		if updater.GetCalls() > 0 {
			t.Errorf("OnHealthChange called %d times with no targets", updater.GetCalls())
		}
	})
}

func TestHealthMonitor_DynamicTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := Config{
			Enabled:  true,
			Interval: 30 * time.Millisecond,
			Fall:     1,
			Rise:     1,
			Timeout:  1 * time.Second,
		}

		provider := &mockTargetProvider{
			targets: []Target{
				{ID: "a", IP: "example.com", Port: "80", HealthCheckPath: "/health"},
			},
		}

		monitor, closeServer := newTestMonitor(t, config, provider, &mockConfigUpdater{}, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		defer closeServer()

		monitor.Start()

		waitForCondition(t, 2*time.Second, func() bool {
			_, healthy, _ := monitor.stateTracker.GetStats()
			return healthy == 1
		}, "initial target did not become healthy within timeout")

		// Add a new target
		provider.SetTargets([]Target{
			{ID: "a", IP: "example.com", Port: "80", HealthCheckPath: "/health"},
			{ID: "b", IP: "example.com", Port: "80", HealthCheckPath: "/health"},
		})

		waitForCondition(t, 2*time.Second, func() bool {
			_, healthy, _ := monitor.stateTracker.GetStats()
			return healthy == 2
		}, "new dynamic target did not become healthy within timeout")

		_, healthy, _ := monitor.stateTracker.GetStats()

		monitor.Stop()

		if healthy != 2 {
			t.Errorf("%d targets are healthy after adding, want 2", healthy)
		}
	})
}

func TestEmptyRoundClearsUnhealthyExclusions(t *testing.T) {
	updater := &mockConfigUpdater{}
	monitor := NewHealthMonitor(Config{Fall: 1, Rise: 1}, &mockTargetProvider{}, updater, newTestLogger())
	target := Target{ID: "gone"}
	monitor.stateTracker.SyncTargets([]Target{target})
	monitor.stateTracker.RecordResult(Result{Target: target})
	monitor.runCheck()
	monitor.runCheck()
	if updater.GetCalls() != 1 || len(updater.GetLastUnhealthy()) != 0 {
		t.Fatalf("calls %d, exclusions %v", updater.GetCalls(), updater.GetLastUnhealthy())
	}
}
