package websocket

import (
	"testing"
	"time"
)

// Regression test: kicking sessions for roles without any active /ws clients
// (e.g. "admin", "attendant", "hospital_md") previously panicked with
// "assignment to entry in nil map" at Manager.Run.
func TestKickSessions_UninitializedRoleDoesNotPanic(t *testing.T) {
	mgr := NewManager(nil, nil, nil)
	go mgr.Run()

	// Wait briefly for Run loop to initialize default maps.
	time.Sleep(10 * time.Millisecond)

	for _, role := range []string{"admin", "attendant", "hospital_md", "hospital_receptionist"} {
		mgr.SetCurrentSession(role, "user-123", "")
		mgr.KickSessions(role, "user-123")
	}

	// Verify Run loop stayed alive by checking a subsequent round-trip send.
	done := make(chan struct{})
	go func() {
		mgr.SetCurrentSession("user", "user-456", "sess-1")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("Manager.Run loop did not stay responsive after KickSessions on uninitialized role")
	}
}
