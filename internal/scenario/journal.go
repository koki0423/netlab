package scenario

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// FileRunJournal shares the Agent's already secured and exclusively locked
// recovery directory. Its caller must retain that lock until Close.
type FileRunJournal struct{ path string }

func NewFileRunJournal(dir string) (*FileRunJournal, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("scenario journal requires a real directory")
	}
	return &FileRunJournal{path: filepath.Join(dir, "scenario-run.json")}, nil
}

type runEnvelope struct {
	SchemaVersion int `json:"schema_version"`
	Run           Run `json:"run"`
}

func (j *FileRunJournal) LoadRun() (Run, error) {
	info, err := os.Lstat(j.path)
	if errors.Is(err, os.ErrNotExist) {
		return Run{}, nil
	}
	if err != nil {
		return Run{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return Run{}, errors.New("invalid scenario journal file")
	}
	b, err := os.ReadFile(j.path)
	if err != nil {
		return Run{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var envelope runEnvelope
	if err = dec.Decode(&envelope); err != nil {
		return Run{}, fmt.Errorf("decode scenario journal: %w", err)
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		return Run{}, errors.New("invalid scenario journal trailing data")
	}
	if envelope.SchemaVersion != 1 {
		return Run{}, errors.New("unsupported scenario journal schema")
	}
	if err = validateRunRecord(envelope.Run); err != nil {
		return Run{}, fmt.Errorf("invalid scenario journal: %w", err)
	}
	return envelope.Run, nil
}
func (j *FileRunJournal) SaveRun(r Run) error {
	if err := validateRunRecord(r); err != nil {
		return err
	}
	b, err := json.Marshal(runEnvelope{SchemaVersion: 1, Run: r})
	if err != nil {
		return err
	}
	if len(b) > 4<<20 {
		return errors.New("scenario journal exceeds size limit")
	}
	return writeScenarioFile(j.path, b)
}
func writeScenarioFile(path string, b []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".scenario-journal-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	return syncScenarioDirectory(dir)
}
