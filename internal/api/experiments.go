package api

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"netlab/internal/agent"
	"netlab/internal/experiment"
)

func (s *Server) experimentAvailable(w http.ResponseWriter) bool {
	if s.experiments == nil || s.recorder == nil {
		apiError(w, 503, "EXPERIMENT_UNAVAILABLE", "Experiment storage unavailable")
		return false
	}
	return true
}
func experimentError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, experiment.ErrNotFound):
		apiError(w, 404, "NOT_FOUND", "Experiment not found")
	case errors.Is(err, experiment.ErrConflict):
		apiError(w, 409, "EXPERIMENT_CONFLICT", "Experiment conflict")
	case errors.Is(err, experiment.ErrCapacity):
		apiError(w, 503, "EXPERIMENT_CAPACITY", "Experiment capacity reached")
	default:
		log.Printf("experiment: %v", err)
		apiError(w, 503, "EXPERIMENT_UNAVAILABLE", "Experiment storage unavailable")
	}
}

func (s *Server) listExperiments(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.experimentAvailable(w) {
		return
	}
	offset, err := pageOffset(r)
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid offset")
		return
	}
	items, err := s.experiments.ListPage(100, offset)
	if err != nil {
		experimentError(w, err)
		return
	}
	jsonReply(w, 200, items)
}
func pageOffset(r *http.Request) (int, error) {
	v := r.URL.Query().Get("offset")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 1000000 {
		return 0, errors.New("invalid offset")
	}
	return n, nil
}
func (s *Server) experimentEvents(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.experimentAvailable(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	from, to, err := experiment.ParsePeriod(r.URL.Query().Get("from"), r.URL.Query().Get("to"))
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid period")
		return
	}
	offset, err := pageOffset(r)
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid offset")
		return
	}
	if _, err = s.experiments.Get(id); err != nil {
		experimentError(w, err)
		return
	}
	items, err := s.experiments.EventPage(id, from, to, offset, 100)
	if err != nil {
		experimentError(w, err)
		return
	}
	jsonReply(w, 200, items)
}
func (s *Server) startExperiment(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	if !s.experimentAvailable(w) {
		return
	}
	var in struct {
		Name   string `json:"name"`
		Target string `json:"target"`
		Mode   string `json:"mode"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" || len(in.Name) > 200 || len(in.Target) > 256 || (in.Mode != "endpoint" && in.Mode != "bridge") {
		apiError(w, 400, "INVALID_REQUEST", "Invalid experiment")
		return
	}
	snap := s.collector.Current()
	if !snap.Available {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent unavailable")
		return
	}
	var nic any
	for _, v := range snap.Samples {
		if v.Interface.ID == in.Target {
			nic = v.Interface
			break
		}
	}
	if nic == nil {
		apiError(w, 404, "NOT_FOUND", "Interface not found")
		return
	}
	kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	metadata := map[string]any{"schema_version": 1, "interface": nic, "runtime": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH, "kernel": strings.TrimSpace(string(kernel)), "user": u.Name}
	initial := map[string]any{}
	for _, method := range []string{"tc_status", "ingress_owned", "duplex_owned", "bridge_owned"} {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		response, err := s.invoke(ctx, agent.Request{Method: method, User: u.Name, Target: in.Target})
		cancel()
		if err != nil {
			initial[method] = map[string]any{"available": false}
			continue
		}
		initial[method] = map[string]any{"available": true, "target_state": response.TargetState, "operation": response.StepOperation}
	}
	metadata["initial_control"] = initial
	metadata["initial_control_observed_at"] = time.Now().UTC()
	e, err := s.recorder.Start(in.Name, in.Target, in.Mode, metadata)
	if err != nil {
		experimentError(w, err)
		return
	}
	jsonReply(w, 201, e)
}
func (s *Server) getExperiment(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.experimentAvailable(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	from, to, err := experiment.ParsePeriod(r.URL.Query().Get("from"), r.URL.Query().Get("to"))
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid period")
		return
	}
	e, err := s.experiments.Get(id)
	if err != nil {
		experimentError(w, err)
		return
	}
	targets, err := s.experiments.Targets(id)
	if err != nil {
		experimentError(w, err)
		return
	}
	target := r.URL.Query().Get("target")
	if target != "" {
		found := false
		for _, item := range targets {
			if item == target {
				found = true
				break
			}
		}
		if !found {
			apiError(w, 400, "INVALID_REQUEST", "Unknown experiment target")
			return
		}
	} else if len(targets) > 0 {
		target = targets[0]
	}
	summary, err := s.experiments.SummarizeTarget(id, target, from, to)
	if err != nil {
		experimentError(w, err)
		return
	}
	result := map[string]any{"experiment": e, "targets": targets, "summary_target": target, "summary": summary, "recording_error": s.recorder.Error(id)}
	workflow, workflowErr := s.experiments.Workflow(id)
	if workflowErr == nil {
		result["workflow"] = workflow
		if workflow.RunID != "" {
			run, runErr := s.experiments.ScenarioRun(workflow.RunID)
			if runErr == nil {
				run.Document = ""
				result["scenario_run"] = run
			} else if !errors.Is(runErr, experiment.ErrNotFound) {
				experimentError(w, runErr)
				return
			}
		}
	} else if !errors.Is(workflowErr, experiment.ErrNotFound) {
		experimentError(w, workflowErr)
		return
	}
	jsonReply(w, 200, result)
}
func (s *Server) stopExperiment(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, true); !ok {
		return
	}
	if !s.experimentAvailable(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	reserved, err := s.experiments.ExperimentReserved(id)
	if err != nil {
		experimentError(w, err)
		return
	}
	if reserved {
		apiError(w, 409, "EXPERIMENT_CONFLICT", "Stop the linked scenario first")
		return
	}
	if err := s.recorder.Stop(id); err != nil {
		experimentError(w, err)
		return
	}
	e, err := s.experiments.Get(id)
	if err != nil {
		experimentError(w, err)
		return
	}
	jsonReply(w, 200, e)
}
func (s *Server) pinExperiment(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, true); !ok {
		return
	}
	if !s.experimentAvailable(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	var in struct {
		Pinned *bool `json:"pinned"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Pinned == nil {
		apiError(w, 400, "INVALID_REQUEST", "Pinned is required")
		return
	}
	if err := s.experiments.Pin(id, *in.Pinned); err != nil {
		experimentError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func safeCSV(s string) string {
	if strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "=") || strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "+") || strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "-") || strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), "@") {
		return "'" + s
	}
	return s
}
func (s *Server) exportExperiment(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.experimentAvailable(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	from, to, err := experiment.ParsePeriod(r.URL.Query().Get("from"), r.URL.Query().Get("to"))
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid period")
		return
	}
	format := r.URL.Query().Get("format")
	if format != "csv" && format != "json" {
		apiError(w, 400, "INVALID_REQUEST", "Invalid format")
		return
	}
	e, err := s.experiments.Get(id)
	if err != nil {
		experimentError(w, err)
		return
	}
	if e.Status == "running" {
		apiError(w, 409, "EXPERIMENT_RUNNING", "Stop the experiment before exporting")
		return
	}
	reserved, err := s.experiments.ExperimentReserved(id)
	if err != nil {
		experimentError(w, err)
		return
	}
	if reserved {
		apiError(w, 409, "EXPERIMENT_RUNNING", "Wait for scenario recovery before exporting")
		return
	}
	// The legacy export has a single summary. Keep it scoped to the original
	// primary target; do not combine distinct NICs into misleading averages.
	summary, err := s.experiments.SummarizeTarget(id, e.Target, from, to)
	if err != nil {
		experimentError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="netlab-experiment-`+id+`.`+format+`"`)
	if format == "json" {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		_, _ = fmt.Fprint(w, `{"experiment":`)
		_ = enc.Encode(e)
		_, _ = fmt.Fprint(w, `,"summary":`)
		_ = enc.Encode(summary)
		_, _ = fmt.Fprint(w, `,"samples":[`)
		first := true
		err = s.experiments.VisitSamples(id, from, to, func(row experiment.SampleRow) error {
			if !first {
				if _, err := fmt.Fprint(w, ","); err != nil {
					return err
				}
			}
			first = false
			return enc.Encode(row)
		})
		if err == nil {
			_, err = fmt.Fprint(w, `],"events":[`)
		}
		first = true
		if err == nil {
			err = s.experiments.VisitEvents(id, from, to, func(row experiment.EventRow) error {
				if !first {
					if _, err := fmt.Fprint(w, ","); err != nil {
						return err
					}
				}
				first = false
				return enc.Encode(row)
			})
		}
		if err == nil {
			_, err = fmt.Fprintln(w, ` ]}`)
		}
	} else {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		out := csv.NewWriter(w)
		write := func(fields ...string) error {
			for i := range fields {
				fields[i] = safeCSV(fields[i])
			}
			return out.Write(fields)
		}
		err = write("type", "timestamp_ms_utc", "elapsed_ns", "target", "available", "rx_bytes", "tx_bytes", "rx_packets", "tx_packets", "rx_errors", "tx_errors", "rx_drops", "tx_drops", "rx_bps", "tx_bps", "rx_pps", "tx_pps", "event_kind", "data_json")
		if err == nil {
			raw, _ := json.Marshal(e)
			fields := make([]string, 19)
			fields[0] = "experiment"
			fields[18] = string(raw)
			err = write(fields...)
		}
		if err == nil {
			raw, _ := json.Marshal(summary)
			fields := make([]string, 19)
			fields[0] = "summary"
			fields[18] = string(raw)
			err = write(fields...)
		}
		if err == nil {
			err = s.experiments.VisitSamples(id, from, to, func(row experiment.SampleRow) error {
				fields := make([]string, 19)
				fields[0] = "sample"
				fields[1] = strconv.FormatInt(row.TimestampMS, 10)
				fields[2] = strconv.FormatInt(row.ElapsedNS, 10)
				fields[3] = row.Target
				fields[4] = strconv.FormatBool(row.Available)
				if row.Sample != nil {
					if c := row.Sample.Interface.Counters; c != nil {
						fields[5] = strconv.FormatUint(c.RXBytes, 10)
						fields[6] = strconv.FormatUint(c.TXBytes, 10)
						fields[7] = strconv.FormatUint(c.RXPackets, 10)
						fields[8] = strconv.FormatUint(c.TXPackets, 10)
						fields[9] = strconv.FormatUint(c.RXErrors, 10)
						fields[10] = strconv.FormatUint(c.TXErrors, 10)
						fields[11] = strconv.FormatUint(c.RXDrops, 10)
						fields[12] = strconv.FormatUint(c.TXDrops, 10)
					}
					for i, v := range []*float64{row.Sample.Rates.RXBPS, row.Sample.Rates.TXBPS, row.Sample.Rates.RXPPS, row.Sample.Rates.TXPPS} {
						if v != nil {
							fields[13+i] = strconv.FormatFloat(*v, 'g', -1, 64)
						}
					}
				}
				return write(fields...)
			})
		}
		if err == nil {
			err = s.experiments.VisitEvents(id, from, to, func(row experiment.EventRow) error {
				fields := make([]string, 19)
				fields[0] = "event"
				fields[1] = strconv.FormatInt(row.TimestampMS, 10)
				fields[2] = strconv.FormatInt(row.ElapsedNS, 10)
				fields[3] = e.Target
				fields[17] = row.Kind
				fields[18] = string(row.Payload)
				return write(fields...)
			})
		}
		out.Flush()
		if err == nil {
			err = out.Error()
		}
	}
	if err != nil {
		log.Printf("experiment export interrupted: %v", err)
	}
}
