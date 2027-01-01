package healthcheck

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	maxConcurrentChecks = 10
)

// HealthMonitor runs continuous health checks in the background.
type HealthMonitor struct {
	config         Config
	targetProvider TargetProvider
	configUpdater  ConfigUpdater
	checker        *HTTPChecker
	stateTracker   *StateTracker
	logger         *slog.Logger

	mu        sync.Mutex
	running   bool
	stopCh    chan struct{}
	stoppedCh chan struct{}
}

func NewHealthMonitor(
	config Config,
	targetProvider TargetProvider,
	configUpdater ConfigUpdater,
	logger *slog.Logger,
) *HealthMonitor {
	return &HealthMonitor{
		config:         config,
		targetProvider: targetProvider,
		configUpdater:  configUpdater,
		checker:        NewHTTPChecker(config.Timeout),
		stateTracker:   NewStateTracker(config.Fall, config.Rise),
		logger:         logger,
	}
}

// Start begins the health monitoring loop.
// It is safe to call Start multiple times; subsequent calls are no-ops.
func (m *HealthMonitor) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return
	}

	m.running = true
	m.stopCh = make(chan struct{})
	m.stoppedCh = make(chan struct{})

	go m.run()
}

// Stop stops the health monitoring loop and waits for it to finish.
func (m *HealthMonitor) Stop() {
	m.mu.Lock()
	if !m.running {
		m.mu.Unlock()
		return
	}
	close(m.stopCh)
	m.running = false
	stoppedCh := m.stoppedCh
	m.mu.Unlock()

	<-stoppedCh
}

func (m *HealthMonitor) run() {
	defer close(m.stoppedCh)

	m.logger.Info("Health monitor started",
		"interval", m.config.Interval,
		"fall", m.config.Fall,
		"rise", m.config.Rise,
		"timeout", m.config.Timeout)

	m.runCheck()

	ticker := time.NewTicker(m.config.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			m.logger.Info("Health monitor stopped")
			return
		case <-ticker.C:
			m.runCheck()
		}
	}
}

func (m *HealthMonitor) runCheck() {
	targets := m.targetProvider.GetHealthCheckTargets()
	before := m.stateTracker.GetUnhealthyTargets()
	m.stateTracker.SyncTargets(targets)
	if len(targets) == 0 {
		if len(before) > 0 {
			m.configUpdater.OnHealthChange(nil)
		}
		m.logger.Debug("Health check: no targets to check")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), m.config.Interval)
	defer cancel()

	results := m.checker.CheckAll(ctx, targets, maxConcurrentChecks)

	var stateChanged bool
	for _, result := range results {
		if m.stateTracker.RecordResult(result) {
			stateChanged = true
			m.logStateChange(result)
		}
	}

	total, healthy, unhealthy := m.stateTracker.GetStats()
	m.logger.Debug("Health check completed",
		"total", total,
		"healthy", healthy,
		"unhealthy", unhealthy)

	after := m.stateTracker.GetUnhealthyTargets()
	if stateChanged || len(before) != len(after) {
		m.configUpdater.OnHealthChange(after)
	}
}

func (m *HealthMonitor) logStateChange(result Result) {
	state := m.stateTracker.GetState(result.Target.ID)
	if state == StateHealthy {
		m.logger.Info("Backend recovered",
			"app", result.Target.AppName,
			"ip", result.Target.IP,
			"port", result.Target.Port,
			"latency_ms", result.Latency.Milliseconds())
	} else {
		errMsg := ""
		if result.Err != nil {
			errMsg = result.Err.Error()
		}
		m.logger.Warn("Backend marked unhealthy",
			"app", result.Target.AppName,
			"ip", result.Target.IP,
			"port", result.Target.Port,
			"error", errMsg)
	}
}
