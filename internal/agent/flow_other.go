//go:build !linux

package agent

import "netlab/internal/config"

type FlowControl struct{}

func NewFlowControl(config.Config) *FlowControl { return &FlowControl{} }
