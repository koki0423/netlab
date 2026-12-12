// Package experiment stores experiment records separately from the agent journal.
package experiment

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"netlab/internal/monitor"
)

var ErrNotFound = errors.New("experiment not found")
var ErrConflict = errors.New("experiment conflict")
var ErrCapacity = errors.New("experiment storage capacity reached")

type Store struct {
	db       *sql.DB
	read     *sql.DB
	path     string
	maxBytes int64
}

type Experiment struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Target    string          `json:"target"`
	Mode      string          `json:"mode"`
	Status    string          `json:"status"`
	StartedMS int64           `json:"started_ms"`
	EndedMS   *int64          `json:"ended_ms"`
	ElapsedNS int64           `json:"elapsed_ns"`
	Pinned    bool            `json:"pinned"`
	Metadata  json.RawMessage `json:"metadata"`
	Error     string          `json:"error,omitempty"`
}

// Open creates a private database. Existing running sessions cannot be resumed:
// the old process's monotonic clock and any missed observations are unavailable.
func Open(path string, maxBytes int64) (*Store, error) {
	if path == "" || maxBytes < 1048576 {
		return nil, errors.New("invalid experiment database configuration")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Chmod(0600); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	statements := []string{
		"PRAGMA auto_vacuum=INCREMENTAL", "PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON", "PRAGMA busy_timeout=2000",
		`CREATE TABLE IF NOT EXISTS experiment_migrations(version INTEGER PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS experiments(id TEXT PRIMARY KEY,name TEXT NOT NULL,target TEXT NOT NULL,mode TEXT NOT NULL,status TEXT NOT NULL,started_ms INTEGER NOT NULL,ended_ms INTEGER,elapsed_ns INTEGER NOT NULL DEFAULT 0,pinned INTEGER NOT NULL DEFAULT 0,metadata TEXT NOT NULL,error TEXT NOT NULL DEFAULT '')`,
		`CREATE UNIQUE INDEX IF NOT EXISTS experiments_active_target ON experiments(target) WHERE status='running'`,
		`CREATE TABLE IF NOT EXISTS experiment_targets(experiment_id TEXT NOT NULL REFERENCES experiments(id) ON DELETE CASCADE,target TEXT NOT NULL,position INTEGER NOT NULL,active INTEGER NOT NULL DEFAULT 1,PRIMARY KEY(experiment_id,target))`,
		`CREATE UNIQUE INDEX IF NOT EXISTS experiment_targets_active ON experiment_targets(target) WHERE active=1`,
		`CREATE TABLE IF NOT EXISTS experiment_workflows(experiment_id TEXT PRIMARY KEY REFERENCES experiments(id) ON DELETE CASCADE,username TEXT NOT NULL,stop_mode TEXT NOT NULL,duration_ms INTEGER NOT NULL DEFAULT 0,scenario_id TEXT NOT NULL DEFAULT '',run_id TEXT NOT NULL DEFAULT '',stop_requested INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE IF NOT EXISTS experiment_scenario_documents(experiment_id TEXT PRIMARY KEY REFERENCES experiments(id) ON DELETE CASCADE,document TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS experiment_samples(id INTEGER PRIMARY KEY,experiment_id TEXT NOT NULL REFERENCES experiments(id) ON DELETE CASCADE,timestamp_ms INTEGER NOT NULL,elapsed_ns INTEGER NOT NULL,sequence INTEGER NOT NULL,available INTEGER NOT NULL,sample TEXT,rx_bps REAL,tx_bps REAL,rx_pps REAL,tx_pps REAL,interval_ns INTEGER,interval_start_ms INTEGER,rx_delta TEXT,tx_delta TEXT)`,
		`CREATE INDEX IF NOT EXISTS experiment_samples_time ON experiment_samples(experiment_id,timestamp_ms,id)`,
		`CREATE TABLE IF NOT EXISTS experiment_events(id INTEGER PRIMARY KEY,experiment_id TEXT NOT NULL REFERENCES experiments(id) ON DELETE CASCADE,timestamp_ms INTEGER NOT NULL,elapsed_ns INTEGER NOT NULL,kind TEXT NOT NULL,payload TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS experiment_events_time ON experiment_events(experiment_id,timestamp_ms,id)`,
		`CREATE TABLE IF NOT EXISTS scenarios(id TEXT PRIMARY KEY,name TEXT NOT NULL,revision INTEGER NOT NULL,document TEXT NOT NULL,created_ms INTEGER NOT NULL,updated_ms INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS scenario_internal(scenario_id TEXT PRIMARY KEY REFERENCES scenarios(id) ON DELETE CASCADE)`,
		`CREATE INDEX IF NOT EXISTS scenarios_updated ON scenarios(updated_ms,id)`,
		`CREATE TABLE IF NOT EXISTS scenario_runs(id TEXT PRIMARY KEY,scenario_id TEXT NOT NULL,scenario_revision INTEGER NOT NULL,username TEXT NOT NULL,status TEXT NOT NULL,created_ms INTEGER NOT NULL,updated_ms INTEGER NOT NULL,started_ms INTEGER NOT NULL DEFAULT 0,finished_ms INTEGER NOT NULL DEFAULT 0,active_index INTEGER NOT NULL DEFAULT -1,error TEXT NOT NULL DEFAULT '',document TEXT NOT NULL,bindings TEXT NOT NULL,experiment_links TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS scenario_runs_scenario ON scenario_runs(scenario_id,created_ms DESC,id DESC)`,
		`CREATE TABLE IF NOT EXISTS scenario_run_targets(run_id TEXT NOT NULL REFERENCES scenario_runs(id) ON DELETE CASCADE,target TEXT NOT NULL,experiment_id TEXT NOT NULL DEFAULT '',active INTEGER NOT NULL DEFAULT 1,PRIMARY KEY(run_id,target))`,
		`CREATE UNIQUE INDEX IF NOT EXISTS scenario_active_target ON scenario_run_targets(target) WHERE active=1`,
		`CREATE TABLE IF NOT EXISTS scenario_run_events(run_id TEXT NOT NULL REFERENCES scenario_runs(id) ON DELETE CASCADE,event_index INTEGER NOT NULL,data TEXT NOT NULL,PRIMARY KEY(run_id,event_index))`,
		`CREATE TABLE IF NOT EXISTS scenario_run_sampling(run_id TEXT PRIMARY KEY REFERENCES scenario_runs(id) ON DELETE CASCADE,interval_ms INTEGER NOT NULL,status TEXT NOT NULL,error TEXT NOT NULL DEFAULT '',sample_count INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE IF NOT EXISTS scenario_run_samples(run_id TEXT NOT NULL REFERENCES scenario_runs(id) ON DELETE CASCADE,sequence INTEGER NOT NULL,timestamp_ms INTEGER NOT NULL,elapsed_ns INTEGER NOT NULL,available INTEGER NOT NULL,data TEXT NOT NULL,PRIMARY KEY(run_id,sequence))`,
		`CREATE TABLE IF NOT EXISTS scenario_experiment_events(run_id TEXT NOT NULL,event_index INTEGER NOT NULL,experiment_id TEXT NOT NULL REFERENCES experiments(id) ON DELETE CASCADE,event_id INTEGER NOT NULL REFERENCES experiment_events(id) ON DELETE CASCADE,PRIMARY KEY(run_id,event_index,experiment_id))`,
		`CREATE TABLE IF NOT EXISTS scenario_experiment_lifecycle(run_id TEXT NOT NULL,experiment_id TEXT NOT NULL REFERENCES experiments(id) ON DELETE CASCADE,kind TEXT NOT NULL,event_id INTEGER NOT NULL REFERENCES experiment_events(id) ON DELETE CASCADE,PRIMARY KEY(run_id,experiment_id,kind))`,
		`CREATE TABLE IF NOT EXISTS topology_peers(id TEXT PRIMARY KEY,interface_id TEXT NOT NULL,name TEXT NOT NULL,address TEXT NOT NULL,note TEXT NOT NULL,revision INTEGER NOT NULL)`,
		`INSERT OR IGNORE INTO experiment_migrations(version) VALUES(1)`,
		`UPDATE experiments SET status='interrupted',ended_ms=COALESCE(ended_ms,CAST(unixepoch('subsec')*1000 AS INTEGER)),error='Web process restarted while recording' WHERE status='running'`,
		`UPDATE experiment_targets SET active=0 WHERE experiment_id IN (SELECT id FROM experiments WHERE status!='running')`,
		`INSERT OR IGNORE INTO experiment_targets(experiment_id,target,position,active) SELECT id,target,0,CASE WHEN status='running' THEN 1 ELSE 0 END FROM experiments`,
	}
	for _, q := range statements {
		if _, err = db.Exec(q); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("initialize experiment database: %w", err)
		}
	}
	rows, err := db.Query(`PRAGMA table_info(experiment_samples)`)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	hasStart, hasTarget := false, false
	for rows.Next() {
		var cid, notnull, pk int
		var name, kind string
		var defaultValue any
		if err = rows.Scan(&cid, &name, &kind, &notnull, &defaultValue, &pk); err != nil {
			_ = rows.Close()
			_ = db.Close()
			return nil, err
		}
		if name == "interval_start_ms" {
			hasStart = true
		}
		if name == "target" {
			hasTarget = true
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if !hasStart {
		if _, err = db.Exec(`ALTER TABLE experiment_samples ADD COLUMN interval_start_ms INTEGER`); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	if !hasTarget {
		if _, err = db.Exec(`ALTER TABLE experiment_samples ADD COLUMN target TEXT NOT NULL DEFAULT ''`); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	if _, err = db.Exec(`UPDATE experiment_samples SET target=(SELECT target FROM experiments WHERE experiments.id=experiment_samples.experiment_id) WHERE target=''`); err != nil {
		_ = db.Close()
		return nil, err
	}
	read, err := sql.Open("sqlite", path)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	read.SetMaxOpenConns(1)
	if _, err = read.Exec(`PRAGMA query_only=ON`); err != nil {
		_ = read.Close()
		_ = db.Close()
		return nil, err
	}
	if _, err = read.Exec(`PRAGMA busy_timeout=2000`); err != nil {
		_ = read.Close()
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, read: read, path: path, maxBytes: maxBytes}, nil
}
func (s *Store) Close() error { return errors.Join(s.read.Close(), s.db.Close()) }

func (s *Store) capacityOK() error {
	var size int64
	for _, p := range []string{s.path, s.path + "-wal"} {
		info, err := os.Stat(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			size += info.Size()
		}
	}
	if size >= s.maxBytes {
		return ErrCapacity
	}
	return nil
}

func (s *Store) Start(name, target, mode string, metadata any) (Experiment, error) {
	return s.StartTargets(name, []string{target}, mode, metadata)
}

func (s *Store) StartTargets(name string, targets []string, mode string, metadata any) (Experiment, error) {
	if len(targets) < 1 || len(targets) > 2 {
		return Experiment{}, errors.New("invalid target count")
	}
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		if target == "" || len(target) > 256 || strings.TrimSpace(target) != target || seen[target] {
			return Experiment{}, errors.New("invalid target")
		}
		seen[target] = true
	}
	target := targets[0]
	name, target = strings.TrimSpace(name), strings.TrimSpace(target)
	if name == "" || len(name) > 200 || target == "" || len(target) > 256 || (mode != "endpoint" && mode != "bridge") {
		return Experiment{}, errors.New("invalid experiment")
	}
	if err := s.capacityOK(); err != nil {
		return Experiment{}, err
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return Experiment{}, err
	}
	e := Experiment{ID: uuid.NewString(), Name: name, Target: target, Mode: mode, Status: "running", StartedMS: time.Now().UTC().UnixMilli(), Metadata: raw}
	tx, err := s.db.Begin()
	if err != nil {
		return Experiment{}, err
	}
	defer tx.Rollback()
	for _, candidate := range targets {
		var count int
		if err = tx.QueryRow(`SELECT (SELECT COUNT(*) FROM experiment_targets WHERE target=? AND active=1)+(SELECT COUNT(*) FROM scenario_run_targets WHERE target=? AND active=1)`, candidate, candidate).Scan(&count); err != nil {
			return Experiment{}, err
		}
		if count != 0 {
			return Experiment{}, ErrConflict
		}
	}
	result, err := tx.Exec(`INSERT INTO experiments(id,name,target,mode,status,started_ms,metadata) VALUES(?,?,?,?,?,?,?)`, e.ID, e.Name, e.Target, e.Mode, e.Status, e.StartedMS, string(raw))
	if err != nil {
		return Experiment{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return Experiment{}, err
	}
	if n != 1 {
		return Experiment{}, ErrConflict
	}
	for i, candidate := range targets {
		if _, err = tx.Exec(`INSERT INTO experiment_targets(experiment_id,target,position,active) VALUES(?,?,?,1)`, e.ID, candidate, i); err != nil {
			return Experiment{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return Experiment{}, err
	}
	return e, nil
}

func (s *Store) Targets(id string) ([]string, error) {
	rows, err := s.read.Query(`SELECT target FROM experiment_targets WHERE experiment_id=? ORDER BY position`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []string
	for rows.Next() {
		var target string
		if err = rows.Scan(&target); err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

const columns = `id,name,target,mode,status,started_ms,ended_ms,elapsed_ns,pinned,metadata,error`

type scanner interface{ Scan(...any) error }

func scanExperiment(row scanner) (Experiment, error) {
	var e Experiment
	var metadata string
	err := row.Scan(&e.ID, &e.Name, &e.Target, &e.Mode, &e.Status, &e.StartedMS, &e.EndedMS, &e.ElapsedNS, &e.Pinned, &metadata, &e.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	}
	e.Metadata = json.RawMessage(metadata)
	return e, err
}
func (s *Store) Get(id string) (Experiment, error) {
	return scanExperiment(s.read.QueryRow(`SELECT `+columns+` FROM experiments WHERE id=?`, id))
}
func (s *Store) List(limit int) ([]Experiment, error) {
	return s.ListPage(limit, 0)
}
func (s *Store) ListPage(limit, offset int) ([]Experiment, error) {
	if limit < 1 || limit > 500 {
		return nil, errors.New("invalid limit")
	}
	if offset < 0 || offset > 1000000 {
		return nil, errors.New("invalid offset")
	}
	rows, err := s.read.Query(`SELECT `+columns+` FROM experiments ORDER BY started_ms DESC,id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Experiment, 0)
	for rows.Next() {
		e, err := scanExperiment(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, e)
	}
	return items, rows.Err()
}
func (s *Store) Finish(id, status, message string, elapsed time.Duration) error {
	if status != "stopped" && status != "failed" && status != "interrupted" {
		return errors.New("invalid status")
	}
	query := `UPDATE experiments SET status=?,ended_ms=?,elapsed_ns=?,error=? WHERE id=? AND status='running'`
	if status == "stopped" {
		query += ` AND NOT EXISTS(SELECT 1 FROM scenario_run_targets WHERE experiment_id=experiments.id AND active=1)`
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(query, status, time.Now().UTC().UnixMilli(), elapsed.Nanoseconds(), message, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConflict
	}
	if _, err = tx.Exec(`UPDATE experiment_targets SET active=0 WHERE experiment_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) Pin(id string, pinned bool) error {
	r, err := s.db.Exec(`UPDATE experiments SET pinned=? WHERE id=?`, pinned, id)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Prune removes expired experiments and scenario history. Its return value
// counts only deleted experiments.
func (s *Store) Prune(before time.Time) (int64, error) {
	cutoff := before.UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// An experiment interrupted by a Web restart may still be reserved by a
	// run whose outcome the Agent has not yet confirmed.
	r, err := tx.Exec(`DELETE FROM experiments
		WHERE pinned=0 AND status!='running' AND ended_ms < ?
		AND id NOT IN (SELECT experiment_id FROM scenario_run_targets WHERE active=1)`, cutoff)
	if err != nil {
		return 0, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return 0, err
	}
	// A locally rejected or interrupted run can have no Agent finish time.
	// Its last terminal update then starts the retention period. Run-owned
	// events, reservations and samples cascade with their parent.
	_, err = tx.Exec(`DELETE FROM scenario_runs
		WHERE status IN `+terminalRunStatusesSQL+`
		AND COALESCE(NULLIF(finished_ms,0), NULLIF(updated_ms,0)) < ?
		AND id NOT IN (SELECT run_id FROM experiment_workflows)
		AND NOT EXISTS (SELECT 1 FROM scenario_run_targets t JOIN experiments e ON e.id=t.experiment_id
		                WHERE t.run_id=scenario_runs.id)`, cutoff)
	if err != nil {
		return 0, err
	}
	// Uploaded copies belong to experiment history. Keep the scenario library
	// and any copy still needed by a run, a workflow or a new upload.
	_, err = tx.Exec(`DELETE FROM scenarios
		WHERE id IN (SELECT scenario_id FROM scenario_internal) AND updated_ms < ?
		AND id NOT IN (SELECT scenario_id FROM experiment_workflows)
		AND NOT EXISTS (SELECT 1 FROM scenario_runs WHERE scenario_id=scenarios.id)`, cutoff)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	// Reclaim free pages even if only scenario data expired, or an earlier
	// process stopped after committing the deletes and before vacuuming.
	if _, err = s.db.Exec(`PRAGMA incremental_vacuum`); err == nil {
		_, err = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return n, err
}

type Record struct {
	Target          string          `json:"target,omitempty"`
	TimestampMS     int64           `json:"timestamp_ms"`
	ElapsedNS       int64           `json:"elapsed_ns"`
	Sequence        uint64          `json:"sequence"`
	Available       bool            `json:"available"`
	Sample          *monitor.Sample `json:"sample"`
	IntervalNS      *int64          `json:"interval_ns,omitempty"`
	IntervalStartMS *int64          `json:"interval_start_ms,omitempty"`
	RXDelta         *string         `json:"rx_delta,omitempty"`
	TXDelta         *string         `json:"tx_delta,omitempty"`
}

func (s *Store) AddSample(id string, rec Record) error {
	if err := s.capacityOK(); err != nil {
		return err
	}
	var raw any
	var rates monitor.Rates
	if rec.Sample != nil {
		b, err := json.Marshal(rec.Sample)
		if err != nil {
			return err
		}
		raw = string(b)
		rates = rec.Sample.Rates
	}
	result, err := s.db.Exec(`INSERT INTO experiment_samples(experiment_id,timestamp_ms,elapsed_ns,sequence,available,sample,rx_bps,tx_bps,rx_pps,tx_pps,interval_ns,interval_start_ms,rx_delta,tx_delta,target) SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,COALESCE(NULLIF(?,''),(SELECT target FROM experiments WHERE id=?)) WHERE EXISTS(SELECT 1 FROM experiments WHERE id=? AND status='running')`, id, rec.TimestampMS, rec.ElapsedNS, rec.Sequence, rec.Available, raw, rates.RXBPS, rates.TXBPS, rates.RXPPS, rates.TXPPS, rec.IntervalNS, rec.IntervalStartMS, rec.RXDelta, rec.TXDelta, rec.Target, id, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}

type Event struct {
	TimestampMS int64           `json:"timestamp_ms"`
	ElapsedNS   int64           `json:"elapsed_ns"`
	Kind        string          `json:"kind"`
	Payload     json.RawMessage `json:"payload"`
}

func (s *Store) AddEvent(id, kind string, payload any, at time.Time, elapsed time.Duration) error {
	if err := s.capacityOK(); err != nil {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	result, err := s.db.Exec(`INSERT INTO experiment_events(experiment_id,timestamp_ms,elapsed_ns,kind,payload) SELECT ?,?,?,?,? WHERE EXISTS(SELECT 1 FROM experiments WHERE id=? AND status='running')`, id, at.UTC().UnixMilli(), elapsed.Nanoseconds(), kind, string(raw), id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}
