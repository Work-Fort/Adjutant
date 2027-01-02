// SPDX-License-Identifier: Apache-2.0

package hold

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Adjutant/native/internal/statefile"
)

// StateFile is the hold's file in the runner's state directory.
const StateFile = "hold.json"

// PauseFile is the Hive pause's file, beside the hold's.
const PauseFile = "hive-pause.json"

// StateHolding is the stored state of a hold that latches the runner.
const StateHolding = "holding"

// ReasonCorruptState is the partial reason of a state file that could not be
// read: the runner treats it as held.
const ReasonCorruptState = "corrupt_state"

// ErrCorrupt is returned by Load for a hold file that cannot be read.
var ErrCorrupt = errors.New("hold: state file is corrupt")

// Store keeps the runner's hold (hold_id, generation, attempt and state) in a
// file, as a workfort.adjutant.v1.RunnerControlStatus, so that a hold survives
// restarts of the runner and the VM until Flow releases it. The Hive pause is a
// file of its own beside it (PauseFile): each is replaced atomically, neither
// can change or damage the other, and older runners still read the hold.
type Store struct{ path string }

// NewStore returns a Store at path. An empty path keeps nothing.
//
// It is strictly for local, self-hosted runners on a single host and MUST NOT
// be used in Cloud (stateless shared host) mode, where nothing may be written
// to the host's disk. A Gate without a Store (nil) works in memory only: feed
// it Hive's pause state with SetHivePause.
func NewStore(path string) *Store {
	if path == "" {
		return nil
	}
	return &Store{path: path}
}

// Path is the file of the store.
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// Load returns the stored hold, nil when there is none. A file that cannot be
// parsed, or names no hold, is ErrCorrupt.
func (s *Store) Load() (*Interrupt, error) {
	if s == nil {
		return nil, nil
	}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	var st adjutantv1.RunnerControlStatus
	if err := protojson.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if st.GetHoldId() == "" || st.GetStatus() != StateHolding {
		return nil, fmt.Errorf("%w: no held hold in it", ErrCorrupt)
	}
	return &Interrupt{HoldID: st.GetHoldId(), Generation: st.GetGeneration(), Attempt: attemptFromProto(st.GetAttempt())}, nil
}

// Save stores in as held, durably, before the runner acts on it.
func (s *Store) Save(in *Interrupt) error {
	if s == nil {
		return nil
	}
	b, err := protojson.Marshal(&adjutantv1.RunnerControlStatus{
		HoldId:     in.HoldID,
		Generation: in.Generation,
		Attempt:    in.Attempt.proto(),
		Status:     StateHolding,
		UpdatedAt:  timestamppb.Now(),
	})
	if err != nil {
		return err
	}
	return statefile.Write(s.path, b)
}

// Clear removes the stored hold.
func (s *Store) Clear() error {
	if s == nil {
		return nil
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// PausePath is the file of the Hive pause.
func (s *Store) PausePath() string {
	if s == nil {
		return ""
	}
	return filepath.Join(filepath.Dir(s.path), PauseFile)
}

// LoadPause returns the stored Hive pause state, nil when there is none. A
// file that cannot be parsed, or names no state, is ErrCorrupt.
func (s *Store) LoadPause() (*HivePause, error) {
	if s == nil {
		return nil, nil
	}
	b, err := os.ReadFile(s.PausePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	var st struct {
		Paused *bool `json:"paused"`
	}
	var p HivePause
	if err := errors.Join(json.Unmarshal(b, &st), json.Unmarshal(b, &p)); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if st.Paused == nil || (p.Paused && !p.Mode.known()) {
		return nil, fmt.Errorf("%w: no pause state in it", ErrCorrupt)
	}
	return &p, nil
}

// SavePause stores p, durably, before the runner acts on it. A running state is
// stored too: its revisions tell an old emergency stop from a new one.
func (s *Store) SavePause(p HivePause) error {
	if s == nil {
		return nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return statefile.Write(s.PausePath(), b)
}
