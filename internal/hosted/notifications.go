package hosted

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/steveyegge/gastown/internal/atomicfile"
)

type NotificationRecord struct {
	Fingerprint string    `json:"fingerprint"`
	SentAt      time.Time `json:"sent_at"`
}

type NotificationState struct {
	Version  int                           `json:"version"`
	Critical map[string]NotificationRecord `json:"critical,omitempty"`
	Digest   NotificationRecord            `json:"digest,omitempty"`
}

func notificationPath(root string) string {
	return filepath.Join(root, "deacon", "hosted-notifications.json")
}

func loadNotificationState(root string) (NotificationState, error) {
	state := NotificationState{Version: 1, Critical: map[string]NotificationRecord{}}
	data, err := os.ReadFile(notificationPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, err
	}
	if state.Critical == nil {
		state.Critical = map[string]NotificationRecord{}
	}
	return state, nil
}

func ShouldNotifyCritical(root, key, fingerprint string, now time.Time) (bool, error) {
	state, err := loadNotificationState(root)
	if err != nil {
		return false, err
	}
	prior := state.Critical[key]
	if prior.Fingerprint == fingerprint && now.Sub(prior.SentAt) < 24*time.Hour {
		return false, nil
	}
	state.Critical[key] = NotificationRecord{Fingerprint: fingerprint, SentAt: now}
	return true, atomicfile.WriteJSONWithPerm(notificationPath(root), &state, 0600)
}

func ShouldNotifyDigest(root, fingerprint string, now time.Time) (bool, error) {
	state, err := loadNotificationState(root)
	if err != nil {
		return false, err
	}
	if state.Digest.Fingerprint == fingerprint {
		return false, nil
	}
	state.Digest = NotificationRecord{Fingerprint: fingerprint, SentAt: now}
	return true, atomicfile.WriteJSONWithPerm(notificationPath(root), &state, 0600)
}

func LoadRecommendationSnapshot(root string) (RecommendationSnapshot, error) {
	var value RecommendationSnapshot
	data, err := os.ReadFile(RecommendationSnapshotPath(root))
	if err != nil {
		return value, err
	}
	err = json.Unmarshal(data, &value)
	return value, err
}
