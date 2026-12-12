package api

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"netlab/internal/domain"
	"netlab/internal/experiment"
)

func (s *Server) exportExperimentTable(w http.ResponseWriter, r *http.Request) {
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
	from, to, err := experiment.ParsePeriod(r.URL.Query().Get("from"), r.URL.Query().Get("to"))
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid period")
		return
	}
	format := r.PathValue("kind")
	if format != "samples" && format != "events" {
		apiError(w, 404, "NOT_FOUND", "Unknown export")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="netlab-`+id+`-`+format+`.csv"`)
	out := csv.NewWriter(w)
	utc := func(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }
	seconds := func(ns int64) string { return strconv.FormatFloat(float64(ns)/1e9, 'f', 3, 64) }
	rate := func(v *float64) string {
		if v == nil {
			return ""
		}
		return strconv.FormatFloat(*v, 'g', -1, 64)
	}
	if format == "samples" {
		err = out.Write([]string{"timestamp_utc", "elapsed_seconds", "interface_id", "interface_name", "available", "rx_bps", "tx_bps", "rx_pps", "tx_pps", "rx_bytes", "tx_bytes", "rx_packets", "tx_packets", "rx_errors", "tx_errors", "rx_drops", "tx_drops"})
		if err == nil {
			err = s.experiments.VisitSamples(id, from, to, func(row experiment.SampleRow) error {
				fields := make([]string, 17)
				fields[0] = utc(row.TimestampMS)
				fields[1] = seconds(row.ElapsedNS)
				fields[2] = safeCSV(row.Target)
				fields[4] = strconv.FormatBool(row.Available)
				if row.Sample != nil {
					fields[3] = safeCSV(row.Sample.Interface.Name)
					fields[5] = rate(row.Sample.Rates.RXBPS)
					fields[6] = rate(row.Sample.Rates.TXBPS)
					fields[7] = rate(row.Sample.Rates.RXPPS)
					fields[8] = rate(row.Sample.Rates.TXPPS)
					if c := row.Sample.Interface.Counters; c != nil {
						for i, v := range []uint64{c.RXBytes, c.TXBytes, c.RXPackets, c.TXPackets, c.RXErrors, c.TXErrors, c.RXDrops, c.TXDrops} {
							fields[9+i] = strconv.FormatUint(v, 10)
						}
					}
				}
				return out.Write(fields)
			})
		}
	} else {
		err = out.Write([]string{"timestamp_utc", "elapsed_seconds", "event_kind", "target", "direction", "scheduled_ms", "outcome", "error", "delay_ms", "jitter_ms", "loss_pct", "duplicate_pct", "corrupt_pct", "reorder_pct", "rate_bps", "limit_packets", "data_json"})
		if err == nil {
			err = s.experiments.VisitEvents(id, from, to, func(row experiment.EventRow) error {
				fields := make([]string, 17)
				fields[0] = utc(row.TimestampMS)
				fields[1] = seconds(row.ElapsedNS)
				fields[2] = safeCSV(row.Kind)
				fields[16] = safeCSV(string(row.Payload))
				if row.Kind == "scenario_event" {
					var payload struct {
						Target      string          `json:"target"`
						Direction   string          `json:"direction"`
						ScheduledMS *int64          `json:"scheduled_ms"`
						Outcome     string          `json:"outcome"`
						Error       string          `json:"error"`
						Profile     *domain.Profile `json:"profile"`
					}
					if e := json.Unmarshal(row.Payload, &payload); e != nil {
						return e
					}
					fields[3] = safeCSV(payload.Target)
					fields[4] = safeCSV(payload.Direction)
					if payload.ScheduledMS != nil {
						fields[5] = strconv.FormatInt(*payload.ScheduledMS, 10)
					}
					fields[6] = safeCSV(payload.Outcome)
					fields[7] = safeCSV(payload.Error)
					if p := payload.Profile; p != nil {
						for i, v := range []float64{p.DelayMS, p.JitterMS, p.LossPct, p.DuplicatePct, p.CorruptPct, p.ReorderPct} {
							fields[8+i] = strconv.FormatFloat(v, 'g', -1, 64)
						}
						if p.RateBPS != nil {
							fields[14] = strconv.FormatInt(*p.RateBPS, 10)
						}
						fields[15] = strconv.Itoa(p.LimitPackets)
					}
				}
				return out.Write(fields)
			})
		}
	}
	out.Flush()
	if err == nil {
		err = out.Error()
	}
	if err != nil {
		log.Printf("experiment table export: %v", err)
	}
}

func (s *Server) exportExperimentYAML(w http.ResponseWriter, r *http.Request) {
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
	_, err := s.experiments.Get(id)
	if err != nil {
		experimentError(w, err)
		return
	}
	document, err := s.experiments.WorkflowDocument(id)
	if errors.Is(err, experiment.ErrNotFound) {
		apiError(w, 404, "NOT_FOUND", "No uploaded scenario")
		return
	}
	if err != nil {
		experimentError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="netlab-`+id+`-scenario.yaml"`)
	if _, err = fmt.Fprint(w, document); err != nil && !errors.Is(err, http.ErrHandlerTimeout) {
		log.Printf("scenario export: %v", err)
	}
}
