package gateway

import (
	"context"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
)

func TestSettleContextPreservesInternalFlag(t *testing.T) {
	ctx := billing.WithInternal(context.Background())
	bg, cancel := settleContext(ctx)
	defer cancel()
	if !billing.IsInternal(bg) {
		t.Fatal("settleContext dropped the internal zero-bill marker")
	}
}

func TestSettleContextDetachesCancellation(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	bg, cancel := settleContext(parent)
	defer cancel()
	select {
	case <-bg.Done():
		t.Fatal("settleContext inherited the caller's cancellation")
	default:
	}
}
