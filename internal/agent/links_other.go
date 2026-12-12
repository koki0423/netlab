//go:build !linux

package agent

import (
	"context"
	"errors"
)

func ReadInterfaces(string) ([]Interface, error) { return nil, errors.New("agent requires Linux") }
func ReadInterfacesContext(context.Context, string) ([]Interface, error) {
	return nil, errors.New("agent requires Linux")
}
