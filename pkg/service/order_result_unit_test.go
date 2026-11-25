package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/chantrumps/felix-perp-api/pkg/types"
)

func TestResult_OrderFillConsistency(t *testing.T) {
	rec := StoredOrder{ID: "r-1", Status: OrderStatusOpen, Qty: "100", FilledQty: "40"}
	result := &types.OrderResult{ClientOrderID: "r-1", Status: OrderStatusOpen, FilledQty: "40"}
	if err := OrderFillConsistency(rec, result); err != nil {
		t.Fatalf("consistent state must pass: %v", err)
	}

	rec2 := StoredOrder{ID: "r-2", Status: OrderStatusFilled, Qty: "100", FilledQty: "100"}
	if err := OrderFillConsistency(rec2, result); err == nil {
		t.Fatal("db FILLED vs result OPEN must fail")
	}

	rec3 := StoredOrder{ID: "r-3", Status: OrderStatusCancelled, Qty: "100", FilledQty: "0"}
	result3 := &types.OrderResult{ClientOrderID: "r-3", Status: OrderStatusCancelled, FilledQty: "0"}
	if err := OrderFillConsistency(rec3, result3); err != nil {
		t.Fatalf("cancelled consistency must pass: %v", err)
	}

	rec4 := StoredOrder{ID: "r-4", Status: OrderStatusOpen, Qty: "100", FilledQty: "120"}
	if err := OrderFillConsistency(rec4, result); err == nil {
		t.Fatal("filled_qty > original must fail")
	}

	if err := OrderFillConsistency(rec, nil); err == nil {
		t.Fatal("nil result must fail")
	}
}

func TestResult_CoordinatorWrapsStore(t *testing.T) {
	store := &stubResultStore{reconcileRet: 1}
	stats := &stubFillStatsRepo{fs: FillStats{OrderID: "x", FillCount: 3, AppliedCount: 3}}
	c := NewResultCoordinator(store, stats)

	n, err := c.ReconcileFills(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("reconcile: %d %v", n, err)
	}
	if err := c.RecoverPositions(context.Background()); err != nil {
		t.Fatalf("recover: %v", err)
	}
	fs, err := c.OrderFillState(context.Background(), "x")
	if err != nil || fs.FillCount != 3 || fs.AppliedCount != 3 {
		t.Fatalf("state: %+v %v", fs, err)
	}
	if store.reconcileCount != 1 || !store.recovered {
		t.Fatal("store methods must be invoked")
	}
}

func TestResult_StoreNilIsNotReady(t *testing.T) {
	c := NewResultCoordinator(nil, nil)
	if _, err := c.ReconcileFills(context.Background()); !errors.Is(err, ErrExecutionNotReady) {
		t.Fatalf("want ErrExecutionNotReady, got %v", err)
	}
	if err := c.RecoverPositions(context.Background()); !errors.Is(err, ErrExecutionNotReady) {
		t.Fatalf("want ErrExecutionNotReady, got %v", err)
	}
	if _, err := c.OrderFillState(context.Background(), "x"); !errors.Is(err, ErrExecutionNotReady) {
		t.Fatalf("want ErrExecutionNotReady, got %v", err)
	}
}

type stubResultStore struct {
	reconcileCount int
	reconcileRet   int
	recovered      bool
}

func (s *stubResultStore) RecoverPositions(ctx context.Context) error {
	s.recovered = true
	return nil
}

func (s *stubResultStore) Reconcile(ctx context.Context) (int, error) {
	s.reconcileCount++
	return s.reconcileRet, nil
}

type stubFillStatsRepo struct {
	fs FillStats
}

func (s *stubFillStatsRepo) FillStats(ctx context.Context, orderID string) (FillStats, error) {
	s.fs.OrderID = orderID
	return s.fs, nil
}

var _ = fmt.Sprintf
