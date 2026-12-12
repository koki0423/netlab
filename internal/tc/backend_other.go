//go:build !linux

package tc

import (
	"context"
	"errors"
	"netlab/internal/domain"
	"netlab/internal/transaction"
)

type Identity struct {
	ID    string
	Index int
	Physical bool
	Provenance string
}
type Guard func(context.Context, string) (Identity, error)
type Backend struct{}

func NewBackend(Guard, domain.Limits, func(context.Context) error) (*Backend, error) {
	return nil, errors.New("traffic control requires Linux")
}
func (*Backend) Inspect(context.Context, string) (transaction.Snapshot, error) {
	return transaction.Snapshot{}, errors.New("traffic control requires Linux")
}
func (*Backend) Validate(context.Context, transaction.Snapshot, domain.Profile, bool) error {
	return errors.New("traffic control requires Linux")
}
func (*Backend) Apply(context.Context, transaction.Snapshot, domain.Profile, uint64, bool) error {
	return errors.New("traffic control requires Linux")
}
func (*Backend) Verify(context.Context, transaction.Snapshot, domain.Profile, uint64, bool) (string, error) {
	return "", errors.New("traffic control requires Linux")
}
func (*Backend) Rollback(context.Context, transaction.Snapshot, domain.Profile, uint64, bool, bool) error {
	return errors.New("traffic control requires Linux")
}
