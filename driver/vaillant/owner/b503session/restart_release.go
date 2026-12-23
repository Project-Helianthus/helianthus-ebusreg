package b503session

import "time"

// SetIdleTimeoutForTest replaces the idle auto-disable window of m, so a test
// need not wait it out, and returns the previous window.
func SetIdleTimeoutForTest(m *Manager, window time.Duration) time.Duration {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	previous := m.idleTimeout
	m.idleTimeout = window
	return previous
}

// ReleaseRestartFenceForTest clears the restart fence on m so a test can admit
// the owner gate on this same manager. It is not a recovery path.
func ReleaseRestartFenceForTest(m *Manager) {
	if m == nil {
		return
	}
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.restarted = false
	m.restartFences = map[byte]struct{}{}
	if m.state == Disabled && !m.mutexHeld && m.cleanup == nil {
		m.state = Idle
	}
}
