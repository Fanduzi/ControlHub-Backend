package service

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type fakeEscalationTickStore struct {
	dispatched int
	err        error
	sideEffect func()
}

func (f fakeEscalationTickStore) ProcessDueEscalations(_ context.Context, _ int) (int, error) {
	if f.sideEffect != nil {
		f.sideEffect()
	}
	return f.dispatched, f.err
}

func TestEscalationTicker_ProcessOnceEmitsExactOutcomes(t *testing.T) {
	t.Run("exhausted without step execution emits no dispatched", func(t *testing.T) {
		var got []string
		ticker := NewEscalationTicker(fakeEscalationTickStore{
			dispatched: 0,
			sideEffect: func() { got = append(got, "exhausted") },
		}, EscalationTickerOptions{
			OnOutcome: func(r string) { got = append(got, r) },
		})
		n, err := ticker.ProcessOnce(context.Background())
		if err != nil || n != 0 {
			t.Fatalf("ProcessOnce = (%d, %v), want (0, nil)", n, err)
		}
		if !slices.Equal(got, []string{"exhausted"}) {
			t.Fatalf("outcomes = %v, want [exhausted]", got)
		}
	})

	t.Run("dispatched steps and partial batch error emit exact counts", func(t *testing.T) {
		var got []string
		ticker := NewEscalationTicker(fakeEscalationTickStore{
			dispatched: 2,
			err:        errors.New("poisoned sibling"),
		}, EscalationTickerOptions{
			OnOutcome: func(r string) { got = append(got, r) },
		})
		n, err := ticker.ProcessOnce(context.Background())
		if err == nil || n != 2 {
			t.Fatalf("ProcessOnce = (%d, %v), want (2, error)", n, err)
		}
		if !slices.Equal(got, []string{"dispatched", "dispatched", "error"}) {
			t.Fatalf("outcomes = %v, want [dispatched dispatched error]", got)
		}
	})
}
