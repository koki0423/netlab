//go:build !linux

package topology

import (
	"context"
	"errors"

	"netlab/internal/domain"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

func RunBridgeProbe() error { return errors.New("bridge probe requires Linux") }

type LinkSteps struct {
	ManagementInterface string
	Limits              domain.Limits
	Guard               tc.Guard
	PortGuard           func(context.Context, string, int) (tc.Identity, error)
	SeedProbe           func(context.Context) error
}

func NewLinkStep(string) (transaction.Step, error) {
	return transaction.Step{}, errors.New("topology operations require Linux")
}
func NewLinkUpStep(transaction.Step) (transaction.Step, error) {
	return transaction.Step{}, errors.New("topology operations require Linux")
}
func (*LinkSteps) InspectStep(context.Context, transaction.Step) (transaction.StepState, error) {
	return transaction.StepConflict, errors.New("topology operations require Linux")
}
func (*LinkSteps) ApplyStep(context.Context, transaction.Step) error {
	return errors.New("topology operations require Linux")
}
func (*LinkSteps) CaptureStep(context.Context, transaction.Step) (transaction.Step, error) {
	return transaction.Step{}, errors.New("topology operations require Linux")
}
func (*LinkSteps) UndoStep(context.Context, transaction.Step) error {
	return errors.New("topology operations require Linux")
}
