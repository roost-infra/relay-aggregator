package gateway

import (
	"context"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
)

func TestDetachedBillingContextsPreserveInternalFlag(t *testing.T) {
	ctx := billing.WithInternal(context.Background())
	for name, build := range map[string]func(context.Context) (context.Context, context.CancelFunc){
		"settle":  settleContext,
		"release": releaseContext,
	} {
		bg, cancel := build(ctx)
		if !billing.IsInternal(bg) {
			t.Fatalf("%s context dropped the internal zero-bill marker", name)
		}
		cancel()
	}
}

func TestDetachedBillingContextsDoNotInheritCancellation(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	for name, build := range map[string]func(context.Context) (context.Context, context.CancelFunc){
		"settle":  settleContext,
		"release": releaseContext,
	} {
		bg, cancel := build(parent)
		select {
		case <-bg.Done():
			t.Fatalf("%s context inherited the caller's cancellation", name)
		default:
		}
		cancel()
	}
}
