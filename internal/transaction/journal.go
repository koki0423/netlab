package transaction

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"

	"github.com/google/uuid"
)

// FileJournal stores recovery data in a dedicated, access-restricted directory.
// The caller must ensure a single process owns the directory for its lifetime.
type FileJournal struct {
	path string
	lock io.Closer
}

func NewFileJournal(dir string) (*FileJournal, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("journal directory must be a real directory")
	}
	if err = secureJournalDirectory(dir); err != nil {
		return nil, err
	}
	lock, err := lockJournal(filepath.Join(dir, "journal.lock"))
	if err != nil {
		return nil, err
	}
	return &FileJournal{path: filepath.Join(dir, "journal.json"), lock: lock}, nil
}
func (j *FileJournal) Close() error { return j.lock.Close() }
func (j *FileJournal) Load() (State, error) {
	var state State
	info, err := os.Lstat(j.path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return state, errors.New("invalid journal file")
	}
	b, err := os.ReadFile(j.path)
	if err != nil {
		return state, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&state); err != nil {
		return State{}, fmt.Errorf("decode journal: %w", err)
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		return State{}, errors.New("invalid trailing journal data")
	}
	if state.Operations == nil {
		return State{}, errors.New("journal operations missing")
	}
	if state.SchemaVersion != 1 && state.SchemaVersion != 2 && state.SchemaVersion != 3 && state.SchemaVersion != 4 {
		return State{}, errors.New("unsupported journal schema")
	}
	if state.ScenarioFence != "" {
		if state.SchemaVersion < 4 {
			return State{}, errors.New("scenario fence requires journal version 4")
		}
		if _, err = uuid.Parse(state.ScenarioFence); err != nil {
			return State{}, errors.New("invalid scenario fence")
		}
	}
	if state.SchemaVersion == 1 && len(state.StepOwners) != 0 || state.SchemaVersion != 1 && state.StepOwned != nil {
		return State{}, errors.New("step ownership does not match journal schema")
	}
	if state.StepRecovery != nil {
		if err := validateStepRecord(state.StepRecovery); err != nil {
			return State{}, fmt.Errorf("invalid step recovery: %w", err)
		}
		if state.Active != nil {
			return State{}, errors.New("concurrent recovery records")
		}
		if state.StepOwned != nil || !compatibleStepRecovery(state.StepOwners, state.StepRecovery) {
			return State{}, errors.New("concurrent owned and pending step transactions")
		}
	}
	if state.StepOwned != nil {
		if err := validateOwnedSteps(state.StepOwned); err != nil {
			return State{}, err
		}
		if state.Active != nil || len(state.Owned) != 0 {
			return State{}, errors.New("owned step transaction conflicts with traffic control")
		}
	}
	if err := validateStepOwners(state.StepOwners); err != nil {
		return State{}, err
	}
	if (state.SchemaVersion < 3 && requiresMixedJournal(state)) || !compatibleMixedOwnership(state.Owned, state.Active, state.StepOwners, state.StepRecovery) {
		return State{}, errors.New("incompatible mixed ownership")
	}
	if len(state.StepOperations) > 1024 {
		return State{}, errors.New("too many step operations")
	}
	stepKeys := map[string]bool{}
	for id, op := range state.StepOperations {
		if err := validateStepRecord(&op); err != nil {
			return State{}, fmt.Errorf("invalid step operation: %w", err)
		}
		if op.ID != id || op.User == "" || op.PlanID == "" || op.IdempotencyKey == "" || op.Target == "" || op.Deadline.IsZero() {
			return State{}, errors.New("invalid step operation identity")
		}
		if state.SchemaVersion == 1 && op.UpdateOf != "" {
			return State{}, errors.New("owned update is not supported in version 1 journal")
		}
		key := op.User + "\x00" + op.IdempotencyKey
		if stepKeys[key] {
			return State{}, errors.New("duplicate step idempotency key")
		}
		stepKeys[key] = true
		switch op.Status {
		case "prepared", "applying", "pending", "rolling_back", "degraded":
			if state.StepRecovery == nil || state.StepRecovery.ID != id {
				return State{}, errors.New("orphaned active step operation")
			}
		}
	}
	if state.StepRecovery != nil && state.StepRecovery.PlanID != "" {
		op, ok := state.StepOperations[state.StepRecovery.ID]
		if !ok || !reflect.DeepEqual(op, *state.StepRecovery) {
			return State{}, errors.New("inconsistent step recovery record")
		}
	}
	if state.StepOwned != nil {
		op, ok := state.StepOperations[state.StepOwned.ID]
		if !ok || !reflect.DeepEqual(op, *state.StepOwned) {
			return State{}, errors.New("inconsistent owned step record")
		}
	}
	for id, tx := range state.StepOwners {
		op, ok := state.StepOperations[id]
		if !ok || !reflect.DeepEqual(op, tx) {
			return State{}, errors.New("inconsistent owned step record")
		}
	}
	seen := map[string]bool{}
	for id, op := range state.Operations {
		if id == "" || op.ID != id || op.User == "" || op.IdempotencyKey == "" || op.PlanID == "" || op.OwnershipSeed == 0 {
			return State{}, errors.New("invalid journal operation")
		}
		key := op.User + "\x00" + op.IdempotencyKey
		if seen[key] {
			return State{}, errors.New("duplicate idempotency key")
		}
		seen[key] = true
	}
	if state.Active != nil {
		saved, ok := state.Operations[state.Active.ID]
		if !ok || !reflect.DeepEqual(saved, *state.Active) || state.Active.Before.Target == "" || state.Active.Before.Fingerprint == "" || state.Active.Deadline.IsZero() {
			return State{}, errors.New("inconsistent active journal operation")
		}
		if state.Active.Status != "prepared" && state.Active.Status != "pending" && state.Active.Status != "degraded" {
			return State{}, errors.New("invalid active journal status")
		}
		if state.Active.Status == "pending" && state.Active.AppliedFingerprint == "" {
			return State{}, errors.New("pending operation has no fingerprint")
		}
		if state.Active.Status == "degraded" && !state.Degraded {
			return State{}, errors.New("degraded journal flag missing")
		}
	}
	return state, nil
}
func (j *FileJournal) Save(state State) error {
	if state.SchemaVersion != 1 && state.SchemaVersion != 2 && state.SchemaVersion != 3 && state.SchemaVersion != 4 {
		return errors.New("unsupported journal schema")
	}
	if state.ScenarioFence != "" {
		if state.SchemaVersion < 4 {
			return errors.New("scenario fence requires journal version 4")
		}
		if _, err := uuid.Parse(state.ScenarioFence); err != nil {
			return errors.New("invalid scenario fence")
		}
	}
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(b) > 4<<20 {
		return errors.New("journal exceeds size limit")
	}
	dir := filepath.Dir(j.path)
	file, err := os.CreateTemp(dir, ".netlab-journal-*")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if err = file.Chmod(0600); err == nil {
		_, err = file.Write(b)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, j.path); err != nil {
		return err
	}
	return syncDirectory(dir)
}
