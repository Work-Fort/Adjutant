// SPDX-License-Identifier: Apache-2.0

package sharedhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/statefile"
)

// SessionKey names a session. Both parts are immutable IDs, never names, and
// the same AgentID in another Fort is another session.
type SessionKey struct {
	FortID  string `json:"fort_id"`
	AgentID string `json:"agent_id"`
}

func (k SessionKey) String() string { return k.FortID + "/" + k.AgentID }

func (k SessionKey) validate() error {
	if strings.TrimSpace(k.FortID) == "" || strings.TrimSpace(k.AgentID) == "" {
		return errors.New("session key: the Fort ID and the agent ID are required")
	}
	return nil
}

// Event is something an agent is woken for, such as a message.
type Event struct {
	// ID is stable across deliveries of the same event.
	ID        string    `json:"id"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

func (e Event) validate() error {
	if strings.TrimSpace(e.ID) == "" {
		return errors.New("event: the ID is required")
	}
	if strings.TrimSpace(e.Body) == "" {
		return fmt.Errorf("event %q: the body is empty", e.ID)
	}
	return nil
}

// PendingStore keeps the events that no completed turn has handled yet. A
// change is durable once its method returned. Implementations are safe for
// concurrent use and keep the sessions apart.
type PendingStore interface {
	// Put adds event unless one with its ID is pending for key already; added
	// says which. It does not remember committed events.
	Put(ctx context.Context, key SessionKey, event Event) (added bool, err error)
	// List returns the pending events of key, the first delivered first.
	List(ctx context.Context, key SessionKey) ([]Event, error)
	// Commit removes the events with ids from key. Unknown IDs are no error.
	Commit(ctx context.Context, key SessionKey, ids ...string) error
	// Keys returns the sessions with pending events. With an error it still
	// returns those it could read.
	Keys(ctx context.Context) ([]SessionKey, error)
}

// HandoffStore keeps the latest handoff note of each session. A change is
// durable once its method returned. Implementations are safe for concurrent
// use and keep the sessions apart.
//
// The Host deletes a note when its session learns of a revocation. A
// permission that is revoked while the agent sleeps is only noticed if the
// AuthorizationRefresher of the next session reports it, or if the store
// itself stops returning such a note.
type HandoffStore interface {
	// Load returns the note of key; ok is false if there is none.
	Load(ctx context.Context, key SessionKey) (note string, ok bool, err error)
	// Save replaces the note of key.
	Save(ctx context.Context, key SessionKey, note string) error
	// Delete removes the note of key, if any.
	Delete(ctx context.Context, key SessionKey) error
}

// CursorStore keeps how far the messages for each session were read from their
// source. A change is durable once its method returned. Implementations are
// safe for concurrent use and keep the sessions apart.
type CursorStore interface {
	// Load returns the cursor of key; ok is false if there is none.
	Load(ctx context.Context, key SessionKey) (id int64, ok bool, err error)
	// Save replaces the cursor of key.
	Save(ctx context.Context, key SessionKey, id int64) error
}

// keyLocks serializes the access to the file of a session. Sessions rarely
// share a lock, so one Fort's slow write does not hold up the others.
type keyLocks [64]sync.Mutex

func (l *keyLocks) lock(key SessionKey) (unlock func()) {
	sum := keyHash(key)
	m := &l[int(sum[0])%len(l)]
	m.Lock()
	return m.Unlock
}

func keyHash(key SessionKey) [sha256.Size]byte {
	raw, _ := json.Marshal([2]string{key.FortID, key.AgentID}) // unambiguous
	return sha256.Sum256(raw)
}

// keyFile is the path of the file of key. The IDs are hashed: they may hold
// anything, also path separators.
func keyFile(dir string, key SessionKey) string {
	sum := keyHash(key)
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
}

// readKeyFile decodes the file at path into v. A missing file leaves v as it is.
func readKeyFile(path string, v any) (found bool, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return false, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return true, nil
}

func writeKeyFile(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return statefile.Write(path, raw)
}

// removeKeyFile removes path durably, so that a crash does not bring it back.
func removeKeyFile(path string) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// FilePendingStore is a PendingStore with one file per session, each replaced
// atomically. Only one store may use a directory at a time.
//
// It is strictly for local, self-hosted use on a single host and MUST NOT be
// used in Cloud (stateless shared host) mode, where nothing may be written to
// the host's disk: inject another PendingStore there.
type FilePendingStore struct {
	dir   string
	locks keyLocks
}

type pendingFile struct {
	Key    SessionKey `json:"key"`
	Events []Event    `json:"events"`
}

// NewFilePendingStore returns a store in dir, which is created when needed.
func NewFilePendingStore(dir string) *FilePendingStore { return &FilePendingStore{dir: dir} }

func (s *FilePendingStore) read(key SessionKey) (pendingFile, error) {
	f := pendingFile{Key: key}
	if _, err := readKeyFile(keyFile(s.dir, key), &f); err != nil {
		return f, fmt.Errorf("pending events of %s: %w", key, err)
	}
	if f.Key != key {
		return f, fmt.Errorf("pending events of %s: the file belongs to %s", key, f.Key)
	}
	return f, nil
}

// Put implements PendingStore.
func (s *FilePendingStore) Put(_ context.Context, key SessionKey, event Event) (bool, error) {
	defer s.locks.lock(key)()
	f, err := s.read(key)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(f.Events, func(e Event) bool { return e.ID == event.ID }) {
		return false, nil
	}
	f.Events = append(f.Events, event)
	if err := writeKeyFile(keyFile(s.dir, key), f); err != nil {
		return false, fmt.Errorf("pending events of %s: %w", key, err)
	}
	return true, nil
}

// List implements PendingStore.
func (s *FilePendingStore) List(_ context.Context, key SessionKey) ([]Event, error) {
	defer s.locks.lock(key)()
	f, err := s.read(key)
	return f.Events, err
}

// Commit implements PendingStore.
func (s *FilePendingStore) Commit(_ context.Context, key SessionKey, ids ...string) error {
	defer s.locks.lock(key)()
	f, err := s.read(key)
	if err != nil {
		return err
	}
	before := len(f.Events)
	f.Events = slices.DeleteFunc(f.Events, func(e Event) bool { return slices.Contains(ids, e.ID) })
	switch len(f.Events) {
	case before:
		return nil
	case 0:
		err = removeKeyFile(keyFile(s.dir, key))
	default:
		err = writeKeyFile(keyFile(s.dir, key), f)
	}
	if err != nil {
		return fmt.Errorf("pending events of %s: %w", key, err)
	}
	return nil
}

// Keys implements PendingStore.
func (s *FilePendingStore) Keys(context.Context) ([]SessionKey, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pending events: %w", err)
	}
	var keys []SessionKey
	var errs []error
	for _, entry := range entries {
		// A name with a leading dot is an unfinished write.
		if name := entry.Name(); strings.HasPrefix(name, ".") || filepath.Ext(name) != ".json" {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		var f pendingFile
		switch found, err := readKeyFile(path, &f); {
		case err != nil:
			errs = append(errs, fmt.Errorf("pending events: %w", err))
		case !found: // committed meanwhile
		case keyFile(s.dir, f.Key) != path:
			errs = append(errs, fmt.Errorf("pending events: %s belongs to another session", entry.Name()))
		case len(f.Events) > 0:
			keys = append(keys, f.Key)
		}
	}
	return keys, errors.Join(errs...)
}

// FileHandoffStore is a HandoffStore with one file per session, each replaced
// atomically. Only one store may use a directory at a time, and not the one of
// a FilePendingStore.
//
// It is strictly for local, self-hosted use on a single host and MUST NOT be
// used in Cloud (stateless shared host) mode, where nothing may be written to
// the host's disk: inject another HandoffStore there.
type FileHandoffStore struct {
	dir   string
	locks keyLocks
}

type handoffFile struct {
	Key  SessionKey `json:"key"`
	Note string     `json:"note"`
}

// NewFileHandoffStore returns a store in dir, which is created when needed.
func NewFileHandoffStore(dir string) *FileHandoffStore { return &FileHandoffStore{dir: dir} }

// Load implements HandoffStore.
func (s *FileHandoffStore) Load(_ context.Context, key SessionKey) (string, bool, error) {
	defer s.locks.lock(key)()
	var f handoffFile
	found, err := readKeyFile(keyFile(s.dir, key), &f)
	if err == nil && found && f.Key != key {
		err = fmt.Errorf("the file belongs to %s", f.Key)
	}
	if err != nil {
		return "", false, fmt.Errorf("handoff note of %s: %w", key, err)
	}
	return f.Note, found, nil
}

// Save implements HandoffStore.
func (s *FileHandoffStore) Save(_ context.Context, key SessionKey, note string) error {
	defer s.locks.lock(key)()
	if err := writeKeyFile(keyFile(s.dir, key), handoffFile{Key: key, Note: note}); err != nil {
		return fmt.Errorf("handoff note of %s: %w", key, err)
	}
	return nil
}

// Delete implements HandoffStore.
func (s *FileHandoffStore) Delete(_ context.Context, key SessionKey) error {
	defer s.locks.lock(key)()
	if err := removeKeyFile(keyFile(s.dir, key)); err != nil {
		return fmt.Errorf("handoff note of %s: %w", key, err)
	}
	return nil
}

// FileCursorStore is a CursorStore with one file per session, each replaced
// atomically. Only one store may use a directory at a time, and not the one of
// another kind of store.
//
// It is strictly for local, self-hosted use on a single host and MUST NOT be
// used in Cloud (stateless shared host) mode, where nothing may be written to
// the host's disk: inject another CursorStore there.
type FileCursorStore struct {
	dir   string
	locks keyLocks
}

type cursorFile struct {
	Key SessionKey `json:"key"`
	ID  *int64     `json:"id"`
}

// NewFileCursorStore returns a store in dir, which is created when needed.
func NewFileCursorStore(dir string) *FileCursorStore { return &FileCursorStore{dir: dir} }

// Load implements CursorStore.
func (s *FileCursorStore) Load(_ context.Context, key SessionKey) (int64, bool, error) {
	defer s.locks.lock(key)()
	var f cursorFile
	found, err := readKeyFile(keyFile(s.dir, key), &f)
	switch {
	case err != nil || !found:
	case f.Key != key:
		err = fmt.Errorf("the file belongs to %s", f.Key)
	case f.ID == nil || *f.ID < 0:
		err = errors.New("the file has no valid ID")
	default:
		return *f.ID, true, nil
	}
	if err != nil {
		err = fmt.Errorf("cursor of %s: %w", key, err)
	}
	return 0, false, err
}

// Save implements CursorStore.
func (s *FileCursorStore) Save(_ context.Context, key SessionKey, id int64) error {
	defer s.locks.lock(key)()
	if err := writeKeyFile(keyFile(s.dir, key), cursorFile{Key: key, ID: &id}); err != nil {
		return fmt.Errorf("cursor of %s: %w", key, err)
	}
	return nil
}
