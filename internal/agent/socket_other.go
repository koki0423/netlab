//go:build !linux

package agent

import (
	"context"
	"errors"
	"netlab/internal/transaction"
)

func Serve(context.Context, string, uint32, int, string) error {
	return errors.New("agent requires Linux")
}
func RemoveStaleAgentSocket(string) error { return errors.New("agent requires Linux") }
func Read(context.Context, string, uint32) ([]Interface, error) {
	return nil, errors.New("agent requires Linux")
}
func ServeWithControl(context.Context, string, uint32, int, string, *transaction.Manager) error {
	return errors.New("agent requires Linux")
}
func ServeWithScenarioControl(context.Context, string, uint32, int, string, *transaction.Manager, *ScenarioControl) error {
	return errors.New("agent requires Linux")
}
func ServeWithFeatures(context.Context, string, uint32, int, string, *transaction.Manager, *ScenarioControl, *FlowControl, ...string) error {
	return errors.New("agent requires Linux")
}
func Call(context.Context, string, uint32, Request) (Response, error) {
	return Response{}, errors.New("agent requires Linux")
}
