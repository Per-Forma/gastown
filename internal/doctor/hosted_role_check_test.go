package doctor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/steveyegge/gastown/internal/config"
)

func TestHostedRoleDriftRejectedAndCorrectedWithoutLaunch(t *testing.T) {
	root := t.TempDir()
	path := config.TownSettingsPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	raw := `{"type":"town-settings","version":1,"default_agent":"opencode-local","role_agents":{"deacon":"opencode-go","boot":"opencode-go"}}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	check := NewHostedRoleCheck()
	ctx := &CheckContext{TownRoot: root}
	if got := check.Run(ctx); got.Status != StatusError {
		t.Fatalf("drift status=%v", got.Status)
	}
	if err := check.Fix(ctx); err != nil {
		t.Fatal(err)
	}
	settings, err := config.LoadOrCreateTownSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if settings.RoleAgents["deacon"] != "opencode-local" || settings.RoleAgents["boot"] != "opencode-local" {
		t.Fatalf("drift not corrected: %#v", settings.RoleAgents)
	}
	if _, err := os.Stat(filepath.Join(root, "deacon", "hosted-state.json")); !os.IsNotExist(err) {
		t.Fatal("doctor fix acquired or launched hosted work")
	}
}
