package experiment

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"netlab/internal/scenario"
)

type ScenarioRunRecord struct {
	ID               string            `json:"id"`
	ScenarioID       string            `json:"scenario_id"`
	ScenarioRevision int64             `json:"scenario_revision"`
	User             string            `json:"user"`
	Status           string            `json:"status"`
	CreatedMS        int64             `json:"created_ms"`
	UpdatedMS        int64             `json:"updated_ms"`
	StartedMS        int64             `json:"started_ms"`
	FinishedMS       int64             `json:"finished_ms"`
	ActiveIndex      int               `json:"active_index"`
	Error            string            `json:"error,omitempty"`
	Document         string            `json:"yaml,omitempty"`
	Bindings         scenario.Bindings `json:"bindings"`
	ExperimentLinks  map[string]string `json:"experiment_links"`
}

const runColumns = `id,scenario_id,scenario_revision,username,status,created_ms,updated_ms,started_ms,finished_ms,active_index,error,document,bindings,experiment_links`

const terminalRunStatusesSQL = `('completed','cancelled','failed','rejected','interrupted')`

func scanRun(row scanner) (ScenarioRunRecord, error) {
	var r ScenarioRunRecord
	var bindings, links string
	err := row.Scan(&r.ID, &r.ScenarioID, &r.ScenarioRevision, &r.User, &r.Status, &r.CreatedMS, &r.UpdatedMS, &r.StartedMS, &r.FinishedMS, &r.ActiveIndex, &r.Error, &r.Document, &bindings, &links)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if err = json.Unmarshal([]byte(bindings), &r.Bindings); err != nil {
		return r, err
	}
	err = json.Unmarshal([]byte(links), &r.ExperimentLinks)
	return r, err
}

// CreateScenarioRunIntent atomically locks targets against independent
// experiments and competing scenarios before the Agent is contacted.
func (s *Store) CreateScenarioRunIntent(id, scenarioID, user string, revision int64, document string, bindings scenario.Bindings, targets []string, links map[string]string) (ScenarioRunRecord, error) {
	if _, err := uuid.Parse(id); err != nil {
		return ScenarioRunRecord{}, err
	}
	if _, err := uuid.Parse(scenarioID); err != nil {
		return ScenarioRunRecord{}, err
	}
	if user == "" || len(user) > 64 || revision < 1 || len(targets) == 0 || len(targets) > 128 {
		return ScenarioRunRecord{}, errors.New("invalid scenario run intent")
	}
	if err := s.capacityOK(); err != nil {
		return ScenarioRunRecord{}, err
	}
	seen := map[string]bool{}
	for _, target := range targets {
		if target == "" || len(target) > 256 || seen[target] {
			return ScenarioRunRecord{}, errors.New("invalid run target")
		}
		seen[target] = true
	}
	for target, exp := range links {
		if !seen[target] || exp == "" {
			return ScenarioRunRecord{}, errors.New("invalid experiment link")
		}
	}
	b, _ := json.Marshal(bindings)
	if links == nil {
		links = map[string]string{}
	}
	l, err := json.Marshal(links)
	if err != nil {
		return ScenarioRunRecord{}, err
	}
	now := time.Now().UTC().UnixMilli()
	tx, err := s.db.Begin()
	if err != nil {
		return ScenarioRunRecord{}, err
	}
	defer tx.Rollback()
	var savedRevision int64
	var savedDocument string
	if err = tx.QueryRow(`SELECT revision,document FROM scenarios WHERE id=?`, scenarioID).Scan(&savedRevision, &savedDocument); errors.Is(err, sql.ErrNoRows) {
		return ScenarioRunRecord{}, ErrNotFound
	} else if err != nil {
		return ScenarioRunRecord{}, err
	}
	if savedRevision != revision || savedDocument != document {
		return ScenarioRunRecord{}, ErrConflict
	}
	// One Agent owns one durable run journal and a global control fence.
	// Reserve that single execution slot before contacting it so uncertain
	// responses cannot accumulate unbounded, unreconcilable intents.
	var unfinished int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM scenario_runs WHERE status NOT IN ` + terminalRunStatusesSQL).Scan(&unfinished); err != nil {
		return ScenarioRunRecord{}, err
	}
	if unfinished != 0 {
		return ScenarioRunRecord{}, ErrConflict
	}
	for _, target := range targets {
		var activeID string
		err = tx.QueryRow(`SELECT experiment_id FROM experiment_targets WHERE target=? AND active=1`, target).Scan(&activeID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ScenarioRunRecord{}, err
		}
		if activeID != links[target] {
			return ScenarioRunRecord{}, ErrConflict
		}
	}
	_, err = tx.Exec(`INSERT INTO scenario_runs(id,scenario_id,scenario_revision,username,status,created_ms,updated_ms,document,bindings,experiment_links) VALUES(?,?,?,?,'starting',?,?,?,?,?)`, id, scenarioID, revision, user, now, now, document, string(b), string(l))
	if err != nil {
		return ScenarioRunRecord{}, err
	}
	for _, target := range targets {
		if _, err = tx.Exec(`INSERT INTO scenario_run_targets(run_id,target,experiment_id) SELECT ?,?,? WHERE NOT EXISTS(SELECT 1 FROM scenario_run_targets WHERE target=? AND active=1)`, id, target, links[target], target); err != nil {
			return ScenarioRunRecord{}, err
		}
		var owner string
		if err = tx.QueryRow(`SELECT run_id FROM scenario_run_targets WHERE target=? AND active=1`, target).Scan(&owner); err != nil {
			return ScenarioRunRecord{}, err
		}
		if owner != id {
			return ScenarioRunRecord{}, ErrConflict
		}
	}
	if err = tx.Commit(); err != nil {
		return ScenarioRunRecord{}, err
	}
	return s.ScenarioRun(id)
}
func (s *Store) ScenarioRun(id string) (ScenarioRunRecord, error) {
	return scanRun(s.read.QueryRow(`SELECT `+runColumns+` FROM scenario_runs WHERE id=?`, id))
}
func (s *Store) ScenarioRunState(id string) (string, string, error) {
	var status, message string
	err := s.read.QueryRow(`SELECT status,error FROM scenario_runs WHERE id=?`, id).Scan(&status, &message)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return status, message, err
}
func (s *Store) ListScenarioRuns(scenarioID string, offset int) ([]ScenarioRunRecord, error) {
	if offset < 0 || offset > 1000000 {
		return nil, errors.New("invalid offset")
	}
	rows, err := s.read.Query(`SELECT id,scenario_id,scenario_revision,username,status,created_ms,updated_ms,started_ms,finished_ms,active_index,error,'',bindings,experiment_links FROM scenario_runs WHERE scenario_id=? ORDER BY created_ms DESC,id DESC LIMIT 100 OFFSET ?`, scenarioID, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]ScenarioRunRecord, 0, 100)
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	return items, rows.Err()
}
func (s *Store) OpenScenarioRuns() ([]ScenarioRunRecord, error) {
	rows, err := s.read.Query(`SELECT id,scenario_id,scenario_revision,username,status,created_ms,updated_ms,started_ms,finished_ms,active_index,error,'',bindings,experiment_links FROM scenario_runs WHERE status NOT IN ` + terminalRunStatusesSQL + ` ORDER BY created_ms,id LIMIT 129`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]ScenarioRunRecord, 0)
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(items) > 128 {
		return nil, errors.New("too many unfinished scenario runs")
	}
	return items, nil
}
func (s *Store) ScenarioRunEvents(id string, offset int) ([]scenario.EventResult, error) {
	if offset < 0 || offset > 1000000 {
		return nil, errors.New("invalid offset")
	}
	rows, err := s.read.Query(`SELECT data FROM scenario_run_events WHERE run_id=? ORDER BY event_index LIMIT 100 OFFSET ?`, id, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]scenario.EventResult, 0, 100)
	for rows.Next() {
		var raw string
		var result scenario.EventResult
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &result); err != nil {
			return nil, err
		}
		events = append(events, result)
	}
	return events, rows.Err()
}
func terminalScenarioStatus(status string) bool {
	return status == "completed" || status == "cancelled" || status == "failed" || status == "rejected" || status == "interrupted"
}

// UpdateScenarioRun writes status, new or changed event results, and releases
// target locks only once the Agent has reported a terminal state.
func (s *Store) UpdateScenarioRun(id, status, message string, run *scenario.Run, from int) error {
	if err := s.capacityOK(); err != nil {
		return err
	}
	if id == "" || status == "" || from < 0 {
		return errors.New("invalid run update")
	}
	if len(message) > 1024 {
		message = message[:1024]
	}
	var started, finished int64
	active := -1
	if run != nil {
		if run.ID != id || from > len(run.Results) {
			return ErrConflict
		}
		started, finished, active = run.StartedMS, run.FinishedMS, run.ActiveIndex
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`UPDATE scenario_runs SET status=?,error=?,updated_ms=?,started_ms=CASE WHEN ?>0 THEN ? ELSE started_ms END,finished_ms=CASE WHEN ?>0 THEN ? ELSE finished_ms END,active_index=? WHERE id=? AND (status NOT IN `+terminalRunStatusesSQL+` OR status=?)`, status, message, time.Now().UTC().UnixMilli(), started, started, finished, finished, active, id, status)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	if run != nil {
		for _, event := range run.Results[from:] {
			raw, e := json.Marshal(event)
			if e != nil {
				return e
			}
			if _, e = tx.Exec(`INSERT INTO scenario_run_events(run_id,event_index,data) VALUES(?,?,?) ON CONFLICT(run_id,event_index) DO UPDATE SET data=excluded.data WHERE data<>excluded.data`, id, event.Index, string(raw)); e != nil {
				return e
			}
			if event.Outcome == "applying" || event.Index < 0 || event.Index >= len(run.Scenario.Events) {
				continue
			}
			definition := run.Scenario.Events[event.Index]
			targets := []string{definition.Target}
			if run.Scenario.Mode == "inline_bridge" {
				targets = []string{run.Bindings.PortA, run.Bindings.PortB}
			}
			payload, e := json.Marshal(map[string]any{"run_id": id, "event_index": event.Index, "target": definition.Target, "direction": definition.Direction, "profile": definition.Profile, "scheduled_ms": event.ScheduledMS, "started_ms": event.StartedMS, "elapsed_ns": event.ElapsedNS, "delay_ns": event.DelayNS, "finished_ms": event.FinishedMS, "outcome": event.Outcome, "error": event.Error, "experiment_elapsed_clock": "wall_clock_approximation"})
			if e != nil {
				return e
			}
			for _, target := range targets {
				var experimentID string
				var startedMS int64
				e = tx.QueryRow(`SELECT t.experiment_id,e.started_ms FROM scenario_run_targets t JOIN experiments e ON e.id=t.experiment_id WHERE t.run_id=? AND t.target=?`, id, target).Scan(&experimentID, &startedMS)
				if errors.Is(e, sql.ErrNoRows) {
					continue
				}
				if e != nil {
					return e
				}
				var exists int
				if e = tx.QueryRow(`SELECT COUNT(*) FROM scenario_experiment_events WHERE run_id=? AND event_index=? AND experiment_id=?`, id, event.Index, experimentID).Scan(&exists); e != nil {
					return e
				}
				if exists != 0 {
					continue
				}
				insert, e := tx.Exec(`INSERT INTO experiment_events(experiment_id,timestamp_ms,elapsed_ns,kind,payload) VALUES(?,?,?,?,?)`, experimentID, event.StartedMS, (event.StartedMS-startedMS)*int64(time.Millisecond), "scenario_event", string(payload))
				if e != nil {
					return e
				}
				eventID, e := insert.LastInsertId()
				if e != nil {
					return e
				}
				if _, e = tx.Exec(`INSERT INTO scenario_experiment_events(run_id,event_index,experiment_id,event_id) VALUES(?,?,?,?)`, id, event.Index, experimentID, eventID); e != nil {
					return e
				}
			}
		}
	}
	// Persist start and terminal milestones once per linked experiment. A
	// two-port run can link both ports to the same experiment.
	if started > 0 || terminalScenarioStatus(status) {
		rows, e := tx.Query(`SELECT DISTINCT t.experiment_id,e.started_ms FROM scenario_run_targets t JOIN experiments e ON e.id=t.experiment_id JOIN experiment_workflows w ON w.experiment_id=e.id WHERE t.run_id=? AND t.experiment_id<>''`, id)
		if e != nil {
			return e
		}
		type linked struct {
			id      string
			started int64
		}
		var linkedExperiments []linked
		for rows.Next() {
			var item linked
			if e = rows.Scan(&item.id, &item.started); e != nil {
				_ = rows.Close()
				return e
			}
			linkedExperiments = append(linkedExperiments, item)
		}
		if e = rows.Err(); e != nil {
			_ = rows.Close()
			return e
		}
		if e = rows.Close(); e != nil {
			return e
		}
		for _, item := range linkedExperiments {
			for _, milestone := range []struct {
				kind    string
				at      int64
				enabled bool
			}{
				{"scenario_start", started, started > 0},
				{"scenario_end", finished, terminalScenarioStatus(status)},
			} {
				if !milestone.enabled {
					continue
				}
				if milestone.at <= 0 {
					milestone.at = time.Now().UTC().UnixMilli()
				}
				var exists int
				if e = tx.QueryRow(`SELECT COUNT(*) FROM scenario_experiment_lifecycle WHERE run_id=? AND experiment_id=? AND kind=?`, id, item.id, milestone.kind).Scan(&exists); e != nil {
					return e
				}
				if exists != 0 {
					continue
				}
				payload, e := json.Marshal(map[string]any{"run_id": id, "status": status, "error": message, "experiment_elapsed_clock": "wall_clock_approximation"})
				if e != nil {
					return e
				}
				result, e := tx.Exec(`INSERT INTO experiment_events(experiment_id,timestamp_ms,elapsed_ns,kind,payload) VALUES(?,?,?,?,?)`, item.id, milestone.at, (milestone.at-item.started)*int64(time.Millisecond), milestone.kind, string(payload))
				if e != nil {
					return e
				}
				eventID, e := result.LastInsertId()
				if e != nil {
					return e
				}
				if _, e = tx.Exec(`INSERT INTO scenario_experiment_lifecycle(run_id,experiment_id,kind,event_id) VALUES(?,?,?,?)`, id, item.id, milestone.kind, eventID); e != nil {
					return e
				}
			}
		}
	}
	if terminalScenarioStatus(status) {
		if _, err = tx.Exec(`UPDATE scenario_run_targets SET active=0 WHERE run_id=?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) SetScenarioRunUnknown(id, message string) error {
	return s.UpdateScenarioRun(id, "unknown", strings.TrimSpace(message), nil, 0)
}
func (s *Store) ExperimentReserved(id string) (bool, error) {
	var count int
	err := s.read.QueryRow(`SELECT COUNT(*) FROM scenario_run_targets WHERE experiment_id=? AND active=1`, id).Scan(&count)
	return count > 0, err
}
