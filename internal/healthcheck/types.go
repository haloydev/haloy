package healthcheck

import "time"

// Target represents a backend to health check.
type Target struct {
	ID              string // Container ID
	AppName         string
	IP              string
	Port            string
	HealthCheckPath string
}

type Result struct {
	Target  Target
	Healthy bool
	Err     error
	Latency time.Duration
}

type Config struct {
	Enabled  bool
	Interval time.Duration
	Fall     int           // Mark unhealthy after N consecutive failures
	Rise     int           // Mark healthy after N consecutive successes
	Timeout  time.Duration // Per-check timeout
}

func DefaultConfig() Config {
	return Config{
		Enabled:  true,
		Interval: 15 * time.Second,
		Fall:     3,
		Rise:     2,
		Timeout:  5 * time.Second,
	}
}

type TargetState int

const (
	StateHealthy TargetState = iota
	StateUnhealthy
)

type TargetProvider interface {
	GetHealthCheckTargets() []Target
}

type ConfigUpdater interface {
	OnHealthChange(unhealthyTargets []Target)
}
