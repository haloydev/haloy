package healthcheck

import (
	"sync"
)

// targetEntry tracks the health state and check history for a single target.
type targetEntry struct {
	Target               Target
	State                TargetState
	ConsecutiveFailures  int
	ConsecutiveSuccesses int
}

// StateTracker tracks health state for multiple targets with fall/rise thresholds.
// It follows the HAProxy/Traefik pattern:
// - fall: Mark unhealthy after N consecutive failures
// - rise: Mark healthy after N consecutive successes
type StateTracker struct {
	mu      sync.RWMutex
	entries map[string]*targetEntry // keyed by target ID (container ID)
	fall    int
	rise    int
}

func NewStateTracker(fall, rise int) *StateTracker {
	if fall < 1 {
		fall = 1
	}
	if rise < 1 {
		rise = 1
	}
	return &StateTracker{
		entries: make(map[string]*targetEntry),
		fall:    fall,
		rise:    rise,
	}
}

// SyncTargets starts new targets as healthy and reports additions and removals.
// Changes to an existing target's address do not count.
func (st *StateTracker) SyncTargets(targets []Target) bool {
	st.mu.Lock()
	defer st.mu.Unlock()

	currentIDs := make(map[string]struct{}, len(targets))
	changed := false

	for _, t := range targets {
		currentIDs[t.ID] = struct{}{}
		if _, exists := st.entries[t.ID]; !exists {
			st.entries[t.ID] = &targetEntry{
				Target: t,
				State:  StateHealthy,
			}
			changed = true
		} else {
			// A restart can change a target's IP or port.
			st.entries[t.ID].Target = t
		}
	}

	for id := range st.entries {
		if _, exists := currentIDs[id]; !exists {
			delete(st.entries, id)
			changed = true
		}
	}

	return changed
}

// RecordResult reports whether the result changed the target's health state.
func (st *StateTracker) RecordResult(result Result) (stateChanged bool) {
	st.mu.Lock()
	defer st.mu.Unlock()

	entry, exists := st.entries[result.Target.ID]
	if !exists {
		// A target can disappear while a check is in flight.
		return false
	}

	oldState := entry.State

	if result.Healthy {
		entry.ConsecutiveFailures = 0
		entry.ConsecutiveSuccesses++

		if entry.State == StateUnhealthy && entry.ConsecutiveSuccesses >= st.rise {
			entry.State = StateHealthy
		}
	} else {
		entry.ConsecutiveSuccesses = 0
		entry.ConsecutiveFailures++

		if entry.State == StateHealthy && entry.ConsecutiveFailures >= st.fall {
			entry.State = StateUnhealthy
		}
	}

	return entry.State != oldState
}

func (st *StateTracker) GetUnhealthyTargets() []Target {
	st.mu.RLock()
	defer st.mu.RUnlock()

	var unhealthy []Target
	for _, entry := range st.entries {
		if entry.State == StateUnhealthy {
			unhealthy = append(unhealthy, entry.Target)
		}
	}
	return unhealthy
}

// GetState returns StateUnhealthy for unknown targets.
func (st *StateTracker) GetState(targetID string) TargetState {
	st.mu.RLock()
	defer st.mu.RUnlock()

	if entry, exists := st.entries[targetID]; exists {
		return entry.State
	}
	return StateUnhealthy
}

func (st *StateTracker) GetStats() (total, healthy, unhealthy int) {
	st.mu.RLock()
	defer st.mu.RUnlock()

	total = len(st.entries)
	for _, entry := range st.entries {
		if entry.State == StateHealthy {
			healthy++
		} else {
			unhealthy++
		}
	}
	return total, healthy, unhealthy
}
