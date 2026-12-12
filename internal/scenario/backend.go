package scenario

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

// EndpointBackend routes Endpoint and Inline Bridge runs to recovery backends.
type EndpointBackend struct {
	journal     RunJournal
	egress      *EgressBackend
	ingress     *IngressBackend
	bridge      *BridgeBackend
	mixed       *MixedBackend
	ownedDuplex *ownedDuplexBackend
}

func NewEndpointBackend(journal RunJournal, egress *EgressBackend, ingress *IngressBackend, bridge *BridgeBackend) (*EndpointBackend, error) {
	if journal == nil || egress == nil || ingress == nil || bridge == nil {
		return nil, errors.New("endpoint backends and journal are required")
	}
	mixed, err := NewMixedBackend(journal, egress, ingress)
	if err != nil {
		return nil, err
	}
	return &EndpointBackend{journal: journal, egress: egress, ingress: ingress, bridge: bridge, mixed: mixed, ownedDuplex: newOwnedDuplexBackend(egress.manager, egress.gate, filepath.Dir(egress.path))}, nil
}
func (b *EndpointBackend) choose(s Scenario, bindings Bindings) (ExecutionBackend, error) {
	if len(s.Events) == 0 {
		return nil, errors.New("scenario events required")
	}
	if s.Mode == "inline_bridge" {
		if err := b.bridge.ValidateDefinition(s, bindings); err != nil {
			return nil, err
		}
		return b.bridge, nil
	}
	if s.Mode != "endpoint" {
		return nil, errors.New("unsupported scenario mode")
	}
	direction := s.Events[0].EndpointDirection()
	for _, event := range s.Events {
		if event.EndpointDirection() != direction {
			if err := b.mixed.ValidateDefinition(s, bindings); err != nil {
				return nil, err
			}
			return b.mixed, nil
		}
	}
	switch direction {
	case "ingress":
		if err := b.ingress.ValidateDefinition(s, bindings); err != nil {
			return nil, err
		}
		return b.ingress, nil
	case "egress":
		if err := b.egress.ValidateDefinition(s, bindings); err != nil {
			return nil, err
		}
		return b.egress, nil
	default:
		return nil, errors.New("unsupported scenario direction")
	}
}
func (b *EndpointBackend) ValidateDefinition(s Scenario, bindings Bindings) error {
	_, err := b.choose(s, bindings)
	return err
}
func (b *EndpointBackend) pick(id string) (ExecutionBackend, error) {
	r, err := b.journal.LoadRun()
	if err != nil {
		return nil, err
	}
	if r.ID != id {
		return nil, ErrRunConflict
	}
	reservation, e := b.ownedDuplex.read()
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	if e == nil {
		if reservation.RunID == id {
			return b.ownedDuplex, nil
		}
		if reservation.Status != "released" {
			return nil, ErrRunConflict
		}
	}
	return b.choose(r.Scenario, r.Bindings)
}
func (b *EndpointBackend) Prepare(ctx context.Context, id, user string, s Scenario, bindings Bindings) error {
	if s.Mode == "endpoint" {
		for _, owner := range b.egress.manager.LocalStepStatuses() {
			if owner.User != user || owner.Kind != "duplex" {
				continue
			}
			for _, event := range s.Events {
				if event.Target == owner.Target {
					return b.ownedDuplex.Prepare(ctx, id, user, s, bindings)
				}
			}
		}
	}
	v, err := b.choose(s, bindings)
	if err != nil {
		return err
	}
	return v.Prepare(ctx, id, user, s, bindings)
}
func (b *EndpointBackend) Apply(ctx context.Context, id string, index int, event Event) error {
	v, err := b.pick(id)
	if err != nil {
		return err
	}
	return v.Apply(ctx, id, index, event)
}
func (b *EndpointBackend) Restore(ctx context.Context, id string, mayHaveMutated bool) error {
	v, err := b.pick(id)
	if err != nil {
		return err
	}
	return v.Restore(ctx, id, mayHaveMutated)
}
func (b *EndpointBackend) Release(ctx context.Context, id string, retain bool) error {
	v, err := b.pick(id)
	if err != nil {
		return err
	}
	return v.Release(ctx, id, retain)
}
func (b *EndpointBackend) Finalize(ctx context.Context, id string) error {
	v, err := b.pick(id)
	if err != nil {
		return err
	}
	return v.Finalize(ctx, id)
}
