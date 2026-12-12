// Package agent defines the read-only Web-to-Agent protocol.
package agent

import (
	"netlab/internal/domain"
	"netlab/internal/flow"
	"netlab/internal/scenario"
	"netlab/internal/transaction"
	"time"
)

type Counters struct {
	RXBytes   uint64 `json:"rx_bytes,string"`
	TXBytes   uint64 `json:"tx_bytes,string"`
	RXPackets uint64 `json:"rx_packets,string"`
	TXPackets uint64 `json:"tx_packets,string"`
	RXErrors  uint64 `json:"rx_errors,string"`
	TXErrors  uint64 `json:"tx_errors,string"`
	RXDrops   uint64 `json:"rx_drops,string"`
	TXDrops   uint64 `json:"tx_drops,string"`
}

type Interface struct {
	ID               string    `json:"id"`
	Index            int       `json:"ifindex"`
	Name             string    `json:"name"`
	MAC              string    `json:"mac"`
	Kind             string    `json:"kind"`
	EncapType        string    `json:"encap_type"`
	XDPAttached      bool      `json:"xdp_attached"`
	Wireless         bool      `json:"wireless"`
	PhysicalPath     string    `json:"-"`
	PermanentMAC     string    `json:"-"`
	MTU              int       `json:"mtu"`
	State            string    `json:"state"`
	Addresses        []string  `json:"addresses"`
	MasterIndex      *int      `json:"master_ifindex"`
	SpeedBPS         *uint64   `json:"speed_bps"`
	Counters         *Counters `json:"counters"`
	ProtectedReasons []string  `json:"protected_reasons"`
}

type Request struct {
	PreviousBootID   string             `json:"previous_boot_id,omitempty"`
	Method           string             `json:"method"`
	User             string             `json:"user,omitempty"`
	Target           string             `json:"target,omitempty"`
	SecondaryTarget  string             `json:"secondary_target,omitempty"`
	Revision         *uint64            `json:"revision,omitempty"`
	Profile          *domain.Profile    `json:"profile,omitempty"`
	SecondaryProfile *domain.Profile    `json:"secondary_profile,omitempty"`
	Disable          bool               `json:"disable,omitempty"`
	Preflight        bool               `json:"preflight,omitempty"`
	PlanID           string             `json:"plan_id,omitempty"`
	OperationID      string             `json:"operation_id,omitempty"`
	IdempotencyKey   string             `json:"idempotency_key,omitempty"`
	Direction        string             `json:"direction,omitempty"`
	Scenario         *scenario.Scenario `json:"scenario,omitempty"`
	Bindings         *scenario.Bindings `json:"bindings,omitempty"`
	RunID            string             `json:"run_id,omitempty"`
	FlowMode         string             `json:"flow_mode,omitempty"`
	DurationSeconds  int                `json:"duration_seconds,omitempty"`
}
type Response struct {
	Interfaces     []Interface              `json:"interfaces,omitempty"`
	Error          string                   `json:"error,omitempty"`
	Code           string                   `json:"code,omitempty"`
	Plan           *transaction.Plan        `json:"plan,omitempty"`
	Operation      *transaction.Operation   `json:"operation,omitempty"`
	Operations     []transaction.Operation  `json:"operations,omitempty"`
	Revision       *uint64                  `json:"revision,omitempty"`
	Degraded       *bool                    `json:"degraded,omitempty"`
	TargetState    *transaction.TargetState `json:"target_state,omitempty"`
	StepPlan       *transaction.StepPlan    `json:"step_plan,omitempty"`
	StepOperation  *StepOperation           `json:"step_operation,omitempty"`
	StepOperations []StepOperation          `json:"step_operations,omitempty"`
	ScenarioRun    *scenario.Run            `json:"scenario_run,omitempty"`
	Flow           *flow.Snapshot           `json:"flow,omitempty"`
	TCP            *TCPSnapshot             `json:"tcp,omitempty"`
}

type TCPConnection struct {
	Local          string   `json:"local"`
	Remote         string   `json:"remote"`
	InterfaceIndex uint32   `json:"interface_index"`
	State          uint8    `json:"state"`
	RTTMS          *float64 `json:"rtt_ms"`
	TotalRetrans   *uint32  `json:"total_retrans"`
}
type TCPSnapshot struct {
	TimestampMS int64           `json:"timestamp_ms"`
	Scope       string          `json:"scope"`
	Status      string          `json:"status"`
	Connections []TCPConnection `json:"connections"`
	Total       int             `json:"total"`
	Truncated   bool            `json:"truncated"`
	Error       string          `json:"error,omitempty"`
}

// StepOperation excludes kernel recovery steps, cookies and seeds from IPC.
type StepOperation struct {
	ID                string          `json:"id"`
	PlanID            string          `json:"plan_id"`
	Status            string          `json:"status"`
	Deadline          time.Time       `json:"deadline"`
	User              string          `json:"user"`
	Target            string          `json:"target"`
	Desired           *domain.Profile `json:"desired,omitempty"`
	Kind              string          `json:"kind,omitempty"`
	SecondaryTarget   string          `json:"secondary_target,omitempty"`
	SecondaryDesired  *domain.Profile `json:"secondary_desired,omitempty"`
	UpdateOf          string          `json:"update_of,omitempty"`
	DisabledDirection string          `json:"disabled_direction,omitempty"`
	EnableDirection   string          `json:"enable_direction,omitempty"`
	PromotionDesired  *domain.Profile `json:"promotion_desired,omitempty"`
	SharedLegacy      bool            `json:"shared_legacy,omitempty"`
}
