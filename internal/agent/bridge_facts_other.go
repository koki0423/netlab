//go:build !linux

package agent

import (
	"context"
	"errors"
)

func ReadInlinePortFacts(context.Context, string) (InlinePortFacts, error) {
	return InlinePortFacts{}, errors.New("inline topology requires Linux")
}
