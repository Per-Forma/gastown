package doctor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/lock"
)

func TestIdentityCollisionCheck_Run(t *testing.T) {
	const deadPID = 999999999
	// Session $1 owns pane %2. Pane %1 belongs to another session that has gone.
	active := map[string]bool{"two": true, "$1": true, "%2": true}

	tests := []struct {
		name        string
		pid         int
		sessionID   string
		wantStatus  CheckStatus
		wantMessage string
	}{
		{"dead pid, live pane", deadPID, "%2", StatusOK, "1 worker lock(s), all healthy"},
		{"dead pid, pane number equals a session number", deadPID, "%1", StatusWarning, "1 stale lock(s) found"},
		{"dead pid, no session recorded", deadPID, "", StatusWarning, "1 stale lock(s) found"},
		{"live pid, live pane", os.Getpid(), "%2", StatusOK, "1 worker lock(s), all healthy"},
		{"live pid, missing pane", os.Getpid(), "%9", StatusWarning, "1 orphaned lock(s)"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			townRoot := t.TempDir()
			runtimeDir := filepath.Join(townRoot, "gastown", "polecats", "nitro", ".runtime")
			if err := os.MkdirAll(runtimeDir, 0755); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(lock.LockInfo{PID: tt.pid, AcquiredAt: time.Now(), SessionID: tt.sessionID})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(runtimeDir, "agent.lock"), data, 0644); err != nil {
				t.Fatal(err)
			}

			check := NewIdentityCollisionCheck()
			check.activeSessions = func() map[string]bool { return active }

			result := check.Run(&CheckContext{TownRoot: townRoot})
			if result.Status != tt.wantStatus {
				t.Errorf("Status = %v, want %v (details: %v)", result.Status, tt.wantStatus, result.Details)
			}
			if result.Message != tt.wantMessage {
				t.Errorf("Message = %q, want %q", result.Message, tt.wantMessage)
			}
		})
	}
}
