package experiment

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strconv"

	"netlab/internal/metrics"
	"netlab/internal/monitor"
)

type SampleRow struct {
	ID int64 `json:"id"`
	Record
}
type EventRow struct {
	ID int64 `json:"id"`
	Event
}

// VisitSamples streams rows in time order; callers must not reenter this Store.
func (s *Store) VisitSamples(id string, from, to int64, visit func(SampleRow) error) error {
	return visitSamples(s.read, id, from, to, visit)
}

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

func visitSamples(q queryer, id string, from, to int64, visit func(SampleRow) error) error {
	return visitTargetSamples(q, id, "", from, to, visit)
}
func visitTargetSamples(q queryer, id, target string, from, to int64, visit func(SampleRow) error) error {
	rows, err := q.Query(`SELECT id,timestamp_ms,elapsed_ns,sequence,available,sample,interval_ns,interval_start_ms,rx_delta,tx_delta,target FROM experiment_samples WHERE experiment_id=? AND timestamp_ms>=? AND timestamp_ms<=? AND (?='' OR target=?) ORDER BY timestamp_ms,id`, id, from, to, target, target)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r SampleRow
		var raw sql.NullString
		if err = rows.Scan(&r.ID, &r.TimestampMS, &r.ElapsedNS, &r.Sequence, &r.Available, &raw, &r.IntervalNS, &r.IntervalStartMS, &r.RXDelta, &r.TXDelta, &r.Target); err != nil {
			return err
		}
		if raw.Valid {
			r.Sample = &monitor.Sample{}
			if err = json.Unmarshal([]byte(raw.String), r.Sample); err != nil {
				return err
			}
		}
		if err = visit(r); err != nil {
			return err
		}
	}
	return rows.Err()
}
func (s *Store) VisitEvents(id string, from, to int64, visit func(EventRow) error) error {
	rows, err := s.read.Query(`SELECT id,timestamp_ms,elapsed_ns,kind,payload FROM experiment_events WHERE experiment_id=? AND timestamp_ms>=? AND timestamp_ms<=? ORDER BY timestamp_ms,id`, id, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r EventRow
		var raw string
		if err = rows.Scan(&r.ID, &r.TimestampMS, &r.ElapsedNS, &r.Kind, &raw); err != nil {
			return err
		}
		r.Payload = json.RawMessage(raw)
		if err = visit(r); err != nil {
			return err
		}
	}
	return rows.Err()
}
func (s *Store) EventPage(id string, from, to int64, offset, limit int) ([]EventRow, error) {
	if offset < 0 || offset > 1000000 || limit < 1 || limit > 500 {
		return nil, errors.New("invalid page")
	}
	rows, err := s.read.Query(`SELECT id,timestamp_ms,elapsed_ns,kind,payload FROM experiment_events WHERE experiment_id=? AND timestamp_ms>=? AND timestamp_ms<=? ORDER BY timestamp_ms,id LIMIT ? OFFSET ?`, id, from, to, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]EventRow, 0, limit)
	for rows.Next() {
		var row EventRow
		var raw string
		if err = rows.Scan(&row.ID, &row.TimestampMS, &row.ElapsedNS, &row.Kind, &raw); err != nil {
			return nil, err
		}
		row.Payload = json.RawMessage(raw)
		result = append(result, row)
	}
	return result, rows.Err()
}

type Summary struct {
	Metrics     map[string]metrics.Statistics `json:"metrics"`
	WeightedBPS map[string]*float64           `json:"weighted_bps"`
}
type aggregate struct {
	count, missing     int
	mean, m2, min, max float64
	bytes, ns          big.Int
}

func (a *aggregate) add(v *float64, delta *string, ns *int64) {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		a.missing++
		return
	}
	a.count++
	x := *v
	if a.count == 1 {
		a.min = x
		a.max = x
	}
	if x < a.min {
		a.min = x
	}
	if x > a.max {
		a.max = x
	}
	d := x - a.mean
	a.mean += d / float64(a.count)
	a.m2 += d * (x - a.mean)
	if delta != nil && ns != nil && *ns > 0 {
		if n, ok := new(big.Int).SetString(*delta, 10); ok {
			a.bytes.Add(&a.bytes, n)
			a.ns.Add(&a.ns, big.NewInt(*ns))
		}
	}
}
func finite(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

func (s *Store) Summarize(id string, from, to int64) (Summary, error) {
	return s.SummarizeTarget(id, "", from, to)
}
func (s *Store) SummarizeTarget(id, target string, from, to int64) (Summary, error) {
	result := Summary{Metrics: map[string]metrics.Statistics{}, WeightedBPS: map[string]*float64{}}
	if from > to {
		return result, errors.New("invalid period")
	}
	names := []string{"rx_bps", "tx_bps", "rx_pps", "tx_pps"}
	aggs := make([]aggregate, 4)
	tx, err := s.read.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	err = visitTargetSamples(tx, id, target, from, to, func(r SampleRow) error {
		var rates monitor.Rates
		if r.Sample != nil {
			rates = r.Sample.Rates
		}
		rxDelta, txDelta := r.RXDelta, r.TXDelta
		if r.IntervalStartMS == nil || *r.IntervalStartMS < from || *r.IntervalStartMS > r.TimestampMS {
			rxDelta = nil
			txDelta = nil
		}
		aggs[0].add(rates.RXBPS, rxDelta, r.IntervalNS)
		aggs[1].add(rates.TXBPS, txDelta, r.IntervalNS)
		aggs[2].add(rates.RXPPS, nil, nil)
		aggs[3].add(rates.TXPPS, nil, nil)
		return nil
	})
	if err != nil {
		return result, err
	}
	for i, name := range names {
		a := &aggs[i]
		st := metrics.Statistics{Count: a.count, Missing: a.missing}
		if a.count > 0 {
			st.Mean = finite(a.mean)
			st.Min = finite(a.min)
			st.Max = finite(a.max)
			st.StdDev = finite(math.Sqrt(a.m2 / float64(a.count)))
			for _, p := range []struct {
				v   float64
				dst **float64
			}{{.5, &st.P50}, {.95, &st.P95}, {.99, &st.P99}} {
				// Column names are a fixed internal list, never user input.
				q := `SELECT ` + name + ` FROM experiment_samples WHERE experiment_id=? AND timestamp_ms>=? AND timestamp_ms<=? AND (?='' OR target=?) AND ` + name + ` IS NOT NULL ORDER BY ` + name + ` LIMIT 1 OFFSET ?`
				var value float64
				off := int(math.Ceil(p.v*float64(a.count))) - 1
				if err = tx.QueryRow(q, id, from, to, target, target, off).Scan(&value); err != nil {
					return result, err
				}
				*p.dst = finite(value)
			}
		}
		result.Metrics[name] = st
		if i < 2 {
			var weighted *float64
			if a.ns.Sign() > 0 {
				n := new(big.Float).SetInt(&a.bytes)
				n.Mul(n, big.NewFloat(8e9))
				n.Quo(n, new(big.Float).SetInt(&a.ns))
				v, _ := n.Float64()
				weighted = finite(v)
			}
			result.WeightedBPS[name] = weighted
		}
	}
	if err = tx.Commit(); err != nil {
		return result, err
	}
	return result, nil
}

func ParsePeriod(from, to string) (int64, int64, error) {
	lo, hi := int64(0), int64(math.MaxInt64)
	var err error
	if from != "" {
		lo, err = strconv.ParseInt(from, 10, 64)
		if err != nil || lo < 0 {
			return 0, 0, errors.New("invalid from")
		}
	}
	if to != "" {
		hi, err = strconv.ParseInt(to, 10, 64)
		if err != nil || hi < 0 {
			return 0, 0, errors.New("invalid to")
		}
	}
	if lo > hi {
		return 0, 0, errors.New("invalid period")
	}
	return lo, hi, nil
}
