package daemon

import (
	"path/filepath"
	"testing"
)

func TestOffsiteBackupDir(t *testing.T) {
	home := "/home/fake"
	withDir := func(dir string) *DaemonPatrolConfig {
		return &DaemonPatrolConfig{Patrols: &PatrolsConfig{DoltBackup: &DoltBackupConfig{Enabled: true, OffsiteDir: dir}}}
	}

	tests := []struct {
		name   string
		config *DaemonPatrolConfig
		want   string
	}{
		{"nil config", nil, filepath.Join(home, "Sync", "gt-dolt-backup")},
		{"no dolt_backup section", &DaemonPatrolConfig{Patrols: &PatrolsConfig{}}, filepath.Join(home, "Sync", "gt-dolt-backup")},
		{"empty offsite_dir", withDir(""), filepath.Join(home, "Sync", "gt-dolt-backup")},
		{"tilde path", withDir("~/Backups/dolt"), filepath.Join(home, "Backups", "dolt")},
		{"absolute path", withDir("/Volumes/ext/dolt"), "/Volumes/ext/dolt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := offsiteBackupDir(tt.config, home); got != tt.want {
				t.Errorf("offsiteBackupDir() = %q, want %q", got, tt.want)
			}
		})
	}
}
