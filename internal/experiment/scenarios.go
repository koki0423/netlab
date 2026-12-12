package experiment

import (
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

type ScenarioDocument struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Revision  int64  `json:"revision"`
	YAML      string `json:"yaml"`
	CreatedMS int64  `json:"created_ms"`
	UpdatedMS int64  `json:"updated_ms"`
}

func scanScenario(row scanner) (ScenarioDocument, error) {
	var d ScenarioDocument
	err := row.Scan(&d.ID, &d.Name, &d.Revision, &d.YAML, &d.CreatedMS, &d.UpdatedMS)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

const scenarioColumns = `id,name,revision,document,created_ms,updated_ms`

func (s *Store) CreateScenario(name, document string) (ScenarioDocument, error) {
	if err := s.capacityOK(); err != nil {
		return ScenarioDocument{}, err
	}
	now := time.Now().UTC().UnixMilli()
	d := ScenarioDocument{ID: uuid.NewString(), Name: name, Revision: 1, YAML: document, CreatedMS: now, UpdatedMS: now}
	_, err := s.db.Exec(`INSERT INTO scenarios(id,name,revision,document,created_ms,updated_ms) VALUES(?,?,?,?,?,?)`, d.ID, d.Name, d.Revision, d.YAML, d.CreatedMS, d.UpdatedMS)
	return d, err
}

// CreateUploadedScenario stores an immutable copy for an experiment run without
// adding it to the legacy scenario library.
func (s *Store) CreateUploadedScenario(name, document string) (ScenarioDocument, error) {
	if err := s.capacityOK(); err != nil {
		return ScenarioDocument{}, err
	}
	now := time.Now().UTC().UnixMilli()
	d := ScenarioDocument{ID: uuid.NewString(), Name: name, Revision: 1, YAML: document, CreatedMS: now, UpdatedMS: now}
	tx, err := s.db.Begin()
	if err != nil {
		return ScenarioDocument{}, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO scenarios(id,name,revision,document,created_ms,updated_ms) VALUES(?,?,?,?,?,?)`, d.ID, d.Name, d.Revision, d.YAML, now, now); err != nil {
		return ScenarioDocument{}, err
	}
	if _, err = tx.Exec(`INSERT INTO scenario_internal(scenario_id) VALUES(?)`, d.ID); err != nil {
		return ScenarioDocument{}, err
	}
	if err = tx.Commit(); err != nil {
		return ScenarioDocument{}, err
	}
	return d, nil
}
func (s *Store) Scenario(id string) (ScenarioDocument, error) {
	return scanScenario(s.read.QueryRow(`SELECT `+scenarioColumns+` FROM scenarios WHERE id=?`, id))
}
func (s *Store) ListScenarios(limit, offset int) ([]ScenarioDocument, error) {
	if limit < 1 || limit > 100 || offset < 0 || offset > 1000000 {
		return nil, errors.New("invalid page")
	}
	rows, err := s.read.Query(`SELECT id,name,revision,'',created_ms,updated_ms FROM scenarios WHERE NOT EXISTS(SELECT 1 FROM scenario_internal WHERE scenario_id=scenarios.id) ORDER BY updated_ms DESC,id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]ScenarioDocument, 0, limit)
	for rows.Next() {
		d, err := scanScenario(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, d)
	}
	return result, rows.Err()
}
func (s *Store) UpdateScenario(id, name, document string, revision int64) (ScenarioDocument, error) {
	if revision < 1 {
		return ScenarioDocument{}, ErrConflict
	}
	if err := s.capacityOK(); err != nil {
		return ScenarioDocument{}, err
	}
	result, err := s.db.Exec(`UPDATE scenarios SET name=?,document=?,revision=revision+1,updated_ms=? WHERE id=? AND revision=?`, name, document, time.Now().UTC().UnixMilli(), id, revision)
	if err != nil {
		return ScenarioDocument{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return ScenarioDocument{}, err
	}
	if n != 1 {
		if _, err = s.Scenario(id); err != nil {
			return ScenarioDocument{}, err
		}
		return ScenarioDocument{}, ErrConflict
	}
	return s.Scenario(id)
}
func (s *Store) DeleteScenario(id string, revision int64) error {
	if revision < 1 {
		return ErrConflict
	}
	result, err := s.db.Exec(`DELETE FROM scenarios WHERE id=? AND revision=? AND NOT EXISTS(SELECT 1 FROM scenario_runs WHERE scenario_id=? AND status NOT IN `+terminalRunStatusesSQL+`)`, id, revision, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		if _, err = s.Scenario(id); err != nil {
			return err
		}
		return ErrConflict
	}
	return nil
}
