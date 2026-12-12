// Package domain contains transport-independent NetLab types.
package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
)

type Profile struct {
	DelayMS      float64 `json:"delay_ms" yaml:"delay_ms"`
	JitterMS     float64 `json:"jitter_ms" yaml:"jitter_ms"`
	LossPct      float64 `json:"loss_pct" yaml:"loss_pct"`
	DuplicatePct float64 `json:"duplicate_pct" yaml:"duplicate_pct"`
	CorruptPct   float64 `json:"corrupt_pct" yaml:"corrupt_pct"`
	ReorderPct   float64 `json:"reorder_pct" yaml:"reorder_pct"`
	RateBPS      *int64  `json:"rate_bps" yaml:"rate_bps"`
	LimitPackets int     `json:"limit_packets" yaml:"limit_packets"`
}

type Limits struct {
	MaxDelayMS      float64
	MaxLimitPackets int
}

// UnmarshalJSON requires a complete desired profile and rejects duplicate keys.
func (p *Profile) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	tok, err := decoder.Token()
	if err != nil {
		return err
	}
	if tok != json.Delim('{') {
		return errors.New("profile must be an object")
	}
	fields := map[string]json.RawMessage{}
	for decoder.More() {
		tok, err = decoder.Token()
		if err != nil {
			return err
		}
		name, ok := tok.(string)
		if !ok {
			return errors.New("invalid profile field")
		}
		if _, exists := fields[name]; exists {
			return fmt.Errorf("duplicate profile field %s", name)
		}
		var value json.RawMessage
		if err = decoder.Decode(&value); err != nil {
			return err
		}
		fields[name] = value
	}
	if _, err = decoder.Token(); err != nil {
		return err
	}
	var extra any
	if err = decoder.Decode(&extra); err != io.EOF {
		return errors.New("invalid trailing profile data")
	}
	var result Profile
	known := map[string]any{"delay_ms": &result.DelayMS, "jitter_ms": &result.JitterMS, "loss_pct": &result.LossPct, "duplicate_pct": &result.DuplicatePct, "corrupt_pct": &result.CorruptPct, "reorder_pct": &result.ReorderPct, "rate_bps": &result.RateBPS, "limit_packets": &result.LimitPackets}
	for key, raw := range fields {
		dest, ok := known[key]
		if !ok {
			return fmt.Errorf("unknown profile field %s", key)
		}
		if key != "rate_bps" && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return fmt.Errorf("profile field %s must not be null", key)
		}
		if err = json.Unmarshal(raw, dest); err != nil {
			return fmt.Errorf("profile field %s: %w", key, err)
		}
	}
	if len(fields) != len(known) {
		return errors.New("all profile fields are required")
	}
	*p = result
	return nil
}

func (p Profile) Validate(l Limits) error {
	if l.MaxDelayMS <= 0 || math.IsNaN(l.MaxDelayMS) || math.IsInf(l.MaxDelayMS, 0) || l.MaxLimitPackets <= 0 {
		return errors.New("invalid validation limits")
	}
	for name, value := range map[string]float64{"delay_ms": p.DelayMS, "jitter_ms": p.JitterMS, "loss_pct": p.LossPct, "duplicate_pct": p.DuplicatePct, "corrupt_pct": p.CorruptPct, "reorder_pct": p.ReorderPct} {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return fmt.Errorf("%s must be finite and non-negative", name)
		}
	}
	if p.DelayMS > l.MaxDelayMS || p.JitterMS > l.MaxDelayMS {
		return errors.New("delay or jitter exceeds configured limit")
	}
	if p.JitterMS > p.DelayMS {
		return errors.New("jitter must not exceed delay")
	}
	if p.LossPct > 100 || p.DuplicatePct > 100 || p.CorruptPct > 100 || p.ReorderPct > 100 {
		return errors.New("percentages must not exceed 100")
	}
	if p.ReorderPct > 0 && p.DelayMS == 0 {
		return errors.New("reorder requires delay")
	}
	if p.RateBPS != nil && *p.RateBPS <= 0 {
		return errors.New("rate must be positive")
	}
	if p.LimitPackets <= 0 || p.LimitPackets > l.MaxLimitPackets {
		return errors.New("limit_packets outside configured range")
	}
	return nil
}
