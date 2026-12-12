package experiment

import (
	"database/sql"
	"errors"
)

type Workflow struct {
	ExperimentID  string `json:"experiment_id"`
	User          string `json:"user"`
	StopMode      string `json:"stop_mode"`
	DurationMS    int64  `json:"duration_ms"`
	ScenarioID    string `json:"scenario_id,omitempty"`
	RunID         string `json:"run_id,omitempty"`
	StopRequested bool   `json:"stop_requested"`
}

func (s *Store) CreateWorkflow(w Workflow, document string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO experiment_workflows(experiment_id,username,stop_mode,duration_ms,scenario_id,run_id) VALUES(?,?,?,?,?,?)`, w.ExperimentID, w.User, w.StopMode, w.DurationMS, w.ScenarioID, w.RunID); err != nil {
		return err
	}
	if document != "" {
		if _, err = tx.Exec(`INSERT INTO experiment_scenario_documents(experiment_id,document) VALUES(?,?)`, w.ExperimentID, document); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) WorkflowDocument(id string) (string, error) {
	var doc string
	err := s.read.QueryRow(`SELECT document FROM experiment_scenario_documents WHERE experiment_id=?`, id).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return doc, err
}
func (s *Store) Workflow(id string) (Workflow, error) {
	var w Workflow
	err := s.read.QueryRow(`SELECT experiment_id,username,stop_mode,duration_ms,scenario_id,run_id,stop_requested FROM experiment_workflows WHERE experiment_id=?`, id).Scan(&w.ExperimentID, &w.User, &w.StopMode, &w.DurationMS, &w.ScenarioID, &w.RunID, &w.StopRequested)
	if errors.Is(err, sql.ErrNoRows) {
		return w, ErrNotFound
	}
	return w, err
}
func (s *Store) RequestWorkflowStop(id string) error {
	res, err := s.db.Exec(`UPDATE experiment_workflows SET stop_requested=1 WHERE experiment_id=? AND EXISTS (SELECT 1 FROM experiments WHERE id=? AND status='running')`, id, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}
