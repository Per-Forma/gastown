package tmux

import (
	"strings"
	"testing"
)

// Captured from Claude Code 2.1.345, where "No, exit" is preselected.
const trustDialogDefaultNo = ` Accessing workspace:
 /town/rig/polecats/rust/rig
 Quick safety check: Is this a project you created or one you trust?
 ❯ No, exit
   Yes, I trust this folder
 enter to confirm · esc to cancel`

func TestTrustDialogDefaultingToNoIsReportedNotAnswered(t *testing.T) {
	if !trustDialogDefaultsToNo(trustDialogDefaultNo) {
		t.Fatal("dialog not recognized; Enter would quit the agent")
	}
	if msg, blocked := containsBlockingStartupDialog(trustDialogDefaultNo); !blocked || !strings.Contains(msg, "not trusted") {
		t.Fatalf("blocked=%v msg=%q", blocked, msg)
	}
	older := "Quick safety check\n ❯ 1. Yes, I trust this folder\n   2. No, exit"
	if trustDialogDefaultsToNo(older) {
		t.Fatal("older dialog with Yes preselected must keep working")
	}
}
