package dockermode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Record is the controller's last observation, kept on the control volume so
// the devtools service can explain a failure even when the controller is not
// answering. It is evidence for guidance, never a readiness signal: readiness
// comes only from a live exchange on the control socket.
type Record struct {
	Project   string     `json:"project"`
	PID       int        `json:"pid"`
	CheckedAt time.Time  `json:"checked_at"`
	Engine    *Engine    `json:"engine,omitempty"`
	Condition *Condition `json:"condition,omitempty"`
}

// WriteRecord replaces the record atomically, so a reader sees either the
// previous or the new observation.
func WriteRecord(path string, record Record) error {
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".status-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(body); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

// ReadRecord returns os.ErrNotExist when the controller never wrote one.
func ReadRecord(path string) (Record, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return Record{}, err
	}
	var record Record
	if err := json.Unmarshal(body, &record); err != nil {
		return Record{}, err
	}
	return record, nil
}
