// Package scenario validates the declarative scenario format.
package scenario

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
	"netlab/internal/domain"
)

type Scenario struct {
	SchemaVersion      int     `yaml:"schema_version" json:"schema_version"`
	Name               string  `yaml:"name" json:"name"`
	Mode               string  `yaml:"mode" json:"mode"`
	DurationMS         int64   `yaml:"duration_ms" json:"duration_ms"`
	SamplingIntervalMS int     `yaml:"sampling_interval_ms" json:"sampling_interval_ms"`
	RestoreOnFinish    *bool   `yaml:"restore_on_finish" json:"restore_on_finish"`
	Events             []Event `yaml:"events" json:"events"`
}
type Event struct {
	AtMS      int64          `yaml:"at_ms" json:"at_ms"`
	Target    string         `yaml:"target" json:"target"`
	Direction string         `yaml:"direction,omitempty" json:"direction,omitempty"`
	Profile   domain.Profile `yaml:"profile" json:"profile"`
}

const maxDocumentSize = 1 << 20
const MaxDurationMS = int64(24 * 60 * 60 * 1000)
const MaxEvents = 10000

// Parse rejects unknown keys, multiple documents, incomplete profiles and unsafe sizes.
func Parse(input []byte, limits domain.Limits) (Scenario, error) {
	var s Scenario
	if len(input) > maxDocumentSize {
		return s, errors.New("scenario is too large")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(input))
	decoder.KnownFields(true)
	if err := decoder.Decode(&s); err != nil {
		return s, fmt.Errorf("decode scenario: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return s, errors.New("multiple documents are not allowed")
		}
		return s, err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(input, &root); err != nil {
		return s, err
	}
	if err := requiredFields(&root); err != nil {
		return s, err
	}
	return s, s.Validate(limits)
}

func (s Scenario) Validate(limits domain.Limits) error {
	if s.SchemaVersion != 1 {
		return errors.New("unsupported schema_version")
	}
	if strings.TrimSpace(s.Name) == "" || len(s.Name) > 200 {
		return errors.New("name must contain 1..200 bytes")
	}
	if s.Mode != "endpoint" && s.Mode != "inline_bridge" {
		return errors.New("unsupported mode")
	}
	if s.DurationMS <= 0 || s.DurationMS > MaxDurationMS {
		return errors.New("duration_ms must be positive and at most 24 hours")
	}
	if s.SamplingIntervalMS < 250 || s.SamplingIntervalMS > 10000 {
		return errors.New("sampling_interval_ms must be 250..10000")
	}
	if s.RestoreOnFinish == nil {
		return errors.New("restore_on_finish is required")
	}
	if len(s.Events) == 0 || len(s.Events) > MaxEvents {
		return errors.New("event count must be between 1 and 10000")
	}
	var previous int64
	for i, e := range s.Events {
		if e.AtMS < 0 || e.AtMS >= s.DurationMS || (i > 0 && e.AtMS < previous) {
			return fmt.Errorf("event %d: times must be ordered and within duration", i)
		}
		if strings.TrimSpace(e.Target) == "" || len(e.Target) > 256 || strings.TrimSpace(e.Target) != e.Target {
			return fmt.Errorf("event %d: invalid target", i)
		}
		if s.Mode == "inline_bridge" && e.Target != "a_to_b" && e.Target != "b_to_a" {
			return fmt.Errorf("event %d: invalid inline target", i)
		}
		if s.Mode == "inline_bridge" && e.Direction != "" {
			return fmt.Errorf("event %d: inline target already specifies direction", i)
		}
		if s.Mode == "endpoint" && e.Direction != "" && e.Direction != "ingress" && e.Direction != "egress" {
			return fmt.Errorf("event %d: invalid endpoint direction", i)
		}
		if err := e.Profile.Validate(limits); err != nil {
			return fmt.Errorf("event %d: %w", i, err)
		}
		previous = e.AtMS
	}
	return nil
}

// EndpointDirection keeps version 1 endpoint documents without a direction
// compatible with the original send-only endpoint behavior.
func (e Event) EndpointDirection() string {
	if e.Direction == "" {
		return "egress"
	}
	return e.Direction
}

func requiredFields(root *yaml.Node) error {
	if len(root.Content) != 1 || root.Content[0].Kind != yaml.MappingNode {
		return errors.New("scenario must be a mapping")
	}
	field := func(n *yaml.Node, key string) *yaml.Node {
		if n.Kind != yaml.MappingNode {
			return nil
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				return n.Content[i+1]
			}
		}
		return nil
	}
	n := root.Content[0]
	for _, key := range []string{"schema_version", "name", "mode", "duration_ms", "sampling_interval_ms", "restore_on_finish", "events"} {
		if field(n, key) == nil {
			return fmt.Errorf("missing %s", key)
		}
	}
	events := field(n, "events")
	if events.Kind != yaml.SequenceNode {
		return errors.New("events must be a sequence")
	}
	for i, event := range events.Content {
		for _, key := range []string{"at_ms", "target", "profile"} {
			v := field(event, key)
			if v == nil || v.Tag == "!!null" {
				return fmt.Errorf("event %d: missing %s", i, key)
			}
		}
		if direction := field(event, "direction"); direction != nil && (direction.Kind != yaml.ScalarNode || direction.Tag == "!!null" || direction.Value == "") {
			return fmt.Errorf("event %d: invalid direction", i)
		}
		profile := field(event, "profile")
		for _, key := range []string{"delay_ms", "jitter_ms", "loss_pct", "duplicate_pct", "corrupt_pct", "reorder_pct", "rate_bps", "limit_packets"} {
			v := field(profile, key)
			if v == nil || (key != "rate_bps" && v.Tag == "!!null") {
				return fmt.Errorf("event %d: missing profile.%s", i, key)
			}
		}
	}
	return nil
}
