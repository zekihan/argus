package state

import (
	"context"
	"errors"
	"maps"
)

type Snapshot struct {
	ledger Ledger
}

func OpenSnapshot(path string) (*Snapshot, error) {
	ledger, err := ValidateFile(path)
	if err != nil {
		return nil, err
	}
	return &Snapshot{ledger: ledger}, nil
}

func (s *Snapshot) Load(context.Context) (Ledger, error) {
	return maps.Clone(s.ledger), nil
}

func (*Snapshot) Save(context.Context, Ledger) error {
	return errors.New("state snapshot is read-only")
}
