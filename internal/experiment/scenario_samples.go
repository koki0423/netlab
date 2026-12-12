package experiment

import (
	"database/sql"
	"encoding/json"
	"errors"

	"netlab/internal/monitor"
)

type ScenarioSampling struct {
	IntervalMS  int    `json:"interval_ms"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	SampleCount int    `json:"sample_count"`
}
type ScenarioSample struct {
	Sequence    uint64           `json:"sequence"`
	TimestampMS int64            `json:"timestamp_ms"`
	ElapsedNS   int64            `json:"elapsed_ns"`
	Available   bool             `json:"available"`
	Samples     []monitor.Sample `json:"samples"`
}

func (s *Store) InitScenarioSampling(id string, interval int) error {
	if interval < 250 || interval > 10000 {
		return errors.New("invalid scenario sampling interval")
	}
	_, err := s.db.Exec(`INSERT INTO scenario_run_sampling(run_id,interval_ms,status) VALUES(?,?,'pending')`, id, interval)
	return err
}
func (s *Store) SetScenarioSampling(id, status, message string) error {
	if status != "running" && status != "complete" && status != "incomplete" && status != "failed" && status != "interrupted" && status != "not_started" {
		return errors.New("invalid sampling status")
	}
	if len(message) > 1024 {
		message = message[:1024]
	}
	res, err := s.db.Exec(`UPDATE scenario_run_sampling SET status=?,error=? WHERE run_id=?`, status, message, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	return nil
}
func (s *Store) AddScenarioSample(id string, sample ScenarioSample) error {
	if err := s.capacityOK(); err != nil {
		return err
	}
	if sample.Sequence == 0 || sample.TimestampMS <= 0 || sample.ElapsedNS < 0 {
		return errors.New("invalid scenario sample")
	}
	raw, err := json.Marshal(sample.Samples)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO scenario_run_samples(run_id,sequence,timestamp_ms,elapsed_ns,available,data) VALUES(?,?,?,?,?,?)`, id, sample.Sequence, sample.TimestampMS, sample.ElapsedNS, sample.Available, string(raw)); err != nil {
		return err
	}
	res, err := tx.Exec(`UPDATE scenario_run_sampling SET sample_count=sample_count+1 WHERE run_id=? AND status='running'`, id)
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
	return tx.Commit()
}
func (s *Store) ScenarioSampling(id string) (ScenarioSampling, error) {
	var x ScenarioSampling
	err := s.read.QueryRow(`SELECT interval_ms,status,error,sample_count FROM scenario_run_sampling WHERE run_id=?`, id).Scan(&x.IntervalMS, &x.Status, &x.Error, &x.SampleCount)
	if errors.Is(err, sql.ErrNoRows) {
		return x, ErrNotFound
	}
	return x, err
}
func (s *Store) ScenarioSamples(id string, offset int) ([]ScenarioSample, error) {
	if offset < 0 || offset > 1000000 {
		return nil, errors.New("invalid offset")
	}
	rows, err := s.read.Query(`SELECT sequence,timestamp_ms,elapsed_ns,available,data FROM scenario_run_samples WHERE run_id=? ORDER BY sequence LIMIT 100 OFFSET ?`, id, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ScenarioSample, 0, 100)
	for rows.Next() {
		var x ScenarioSample
		var raw string
		if err = rows.Scan(&x.Sequence, &x.TimestampMS, &x.ElapsedNS, &x.Available, &raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &x.Samples); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
