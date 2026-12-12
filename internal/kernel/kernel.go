// Package kernel defines the boundary for kernel operations.
package kernel

import (
	"context"
	"netlab/internal/domain"
)

type Interface struct {
	Index int    `json:"ifindex"`
	Name  string `json:"name"`
	MAC   string `json:"mac"`
	MTU   int    `json:"mtu"`
}

// Controller implementations must reject changes they cannot safely restore.
type Controller interface {
	Interfaces(context.Context) ([]Interface, error)
	Profile(context.Context, int) (*domain.Profile, error)
	SetProfile(context.Context, int, *domain.Profile) error
}
