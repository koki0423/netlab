//go:build !linux

package tc

import (
	"context"
	"errors"
)

func ConfigureNetlinkTimeout() error { return nil }

func ProbeSeedSupport(context.Context, string) error { return errors.New("netem requires Linux") }
func RunSeedProbe() error                            { return errors.New("netem requires Linux") }
func HasNetAdmin() (bool, error)                     { return false, errors.New("netem requires Linux") }
