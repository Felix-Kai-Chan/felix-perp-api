package service

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/ethereum/go-ethereum/common"
)

// stubCancelPort 用于撤单单元测试：可控状态、事务调用计数与并发闸门。
type stubCancelPort struct {
	mu         sync.Mutex
	orders     map[string]StoredOrder
	inBook     map[string]bool
	commitFn   func(context.Context, string) (int64, error)
	release    map[string]int // orderID -> 有效释放次数
	calls      map[string]int // orderID -> 释放调用次数
	releaseErr error          // 注入释放失败
}

func newStubCancelPort() *stubCancelPort {
	return &stubCancelPort{
		orders:  map[string]StoredOrder{},
		inBook:  map[string]bool{},
		release: map[string]int{},
		calls:   map[string]int{},
	}
}

func (p *stubCancelPort) LoadOrder(ctx context.Context, id string) (StoredOrder, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	o, ok := p.orders[id]
	return o, ok, nil
}

func (p *stubCancelPort) CommitCancelEvent(ctx context.Context, id string) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.commitFn != nil {
		return p.commitFn(ctx, id)
	}
	o, ok := p.orders[id]
	if !ok {
		return 0, errors.New("order not found")
	}
	o.Status = OrderStatusCancelled
	p.orders[id] = o
	return 0, nil
}

func (p *stubCancelPort) IsInBook(orderID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inBook[orderID]
}

func (p *stubCancelPort) RemoveFromBook(orderID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.inBook[orderID] {
		return false
	}
	delete(p.inBook, orderID)
	return true
}

// ReleaseCancelMargin 模拟真实 Margin.ReleaseCancel 的幂等语义：
// 首次释放生效，之后返回 ErrAlreadyReleased。
func (p *stubCancelPort) ReleaseCancelMargin(ctx context.Context, orderID, idemKey string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls[orderID]++
	if p.releaseErr != nil {
		return p.releaseErr
	}
	if p.release[orderID] > 0 {
		return margin.ErrAlreadyReleased
	}
	p.release[orderID]++
	return nil
}

func (p *stubCancelPort) statusOf(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.orders[id].Status
}

// mutexLocker 提供与 Store.LockOrderLifecycle 等价的互斥语义。
type mutexLocker struct{ mu sync.Mutex }

func (l *mutexLocker) LockOrderLifecycle()   { l.mu.Lock() }
func (l *mutexLocker) UnlockOrderLifecycle() { l.mu.Unlock() }

func newCancelEntry(port *stubCancelPort) *OrderEntry {
	return &OrderEntry{
		verifier: &stubVerifier{},
		cancel:   port,
		locker:   &mutexLocker{},
	}
}

func testCancelSig() string { return "0x" + common.Bytes2Hex(make([]byte, 65)) }

// cancelWithValidSig 用未过期的撤单授权调用 CancelOrder（正式 verifier 会校验 expiry）。
func cancelWithValidSig(t *testing.T, entry *OrderEntry, id string, maker common.Address) error {
	t.Helper()
	expiry := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	return entry.CancelOrder(context.Background(), id, maker.Hex(), testCancelSig(), "1", expiry)
}

func stubStored(id, maker, status string, filled, original int64) StoredOrder {
	return StoredOrder{
		ID:        id,
		UserAddr:  maker,
		Side:      "buy",
		Price:     big.NewInt(formalTestPrice).String(),
		Qty:       big.NewInt(original).String(),
		Status:    status,
		FilledQty: big.NewInt(filled).String(),
		Expiry:    4102444800,
	}
}

func TestCancel_LifecycleGuards(t *testing.T) {
	if !IsTerminal(OrderStatusFilled) || !IsTerminal(OrderStatusCancelled) {
		t.Fatal("filled/cancelled must be terminal")
	}
	if IsTerminal(OrderStatusOpen) || IsTerminal(OrderStatusPartial) || IsTerminal(OrderStatusClaimed) {
		t.Fatal("open/partial/claimed must not be terminal")
	}
	if !CanCancel(OrderStatusOpen) || !CanCancel(OrderStatusPartial) {
		t.Fatal("open/partial must be cancellable")
	}
	if CanCancel(OrderStatusFilled) || CanCancel(OrderStatusCancelled) || CanCancel(OrderStatusClaimed) {
		t.Fatal("filled/cancelled/claimed must not be cancellable")
	}
	if err := ValidateCancelTransition(OrderStatusPartial); err != nil {
		t.Fatalf("partial cancel must be valid: %v", err)
	}
	if err := ValidateCancelTransition(OrderStatusFilled); err == nil {
		t.Fatal("filled cancel must be invalid")
	}
	if err := ValidateFinalizeClaim(OrderStatusClaimed, OrderStatusOpen); err != nil {
		t.Fatalf("claimed->open must be valid: %v", err)
	}
	if err := ValidateFinalizeClaim(OrderStatusClaimed, OrderStatusCancelled); err == nil {
		t.Fatal("claimed->cancelled must be invalid")
	}
	if got := NextStatusAfterFill(big.NewInt(100), big.NewInt(100)); got != OrderStatusFilled {
		t.Fatalf("full fill status: %s", got)
	}
	if got := NextStatusAfterFill(big.NewInt(100), big.NewInt(40)); got != OrderStatusPartial {
		t.Fatalf("partial fill status: %s", got)
	}
}

func TestCancel_OpenSuccessReleasesOnce(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-open-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusOpen, 0, 100)
	port.inBook[id] = true

	if err := cancelWithValidSig(t, entry, id, maker); err != nil {
		t.Fatalf("cancel open: %v", err)
	}
	if got := port.statusOf(id); got != OrderStatusCancelled {
		t.Fatalf("status must be CANCELLED, got %s", got)
	}
	if port.IsInBook(id) {
		t.Fatal("order must be removed from book")
	}
	if port.release[id] != 1 {
		t.Fatalf("margin must be released exactly once, got %d", port.release[id])
	}
}

func TestCancel_PartialReleasesRemainder(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-partial-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusPartial, 40, 100)
	port.inBook[id] = true

	if err := cancelWithValidSig(t, entry, id, maker); err != nil {
		t.Fatalf("cancel partial: %v", err)
	}
	if got := port.statusOf(id); got != OrderStatusCancelled {
		t.Fatalf("status must be CANCELLED, got %s", got)
	}
	if port.release[id] != 1 {
		t.Fatalf("release must happen exactly once, got %d", port.release[id])
	}
}

func TestCancel_FilledRejected(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-filled-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusFilled, 100, 100)

	if err := cancelWithValidSig(t, entry, id, maker); !errors.Is(err, ErrAlreadySettled) {
		t.Fatalf("want ErrAlreadySettled, got %v", err)
	}
	if port.calls[id] != 0 {
		t.Fatal("filled order must not attempt margin release")
	}
	if got := port.statusOf(id); got != OrderStatusFilled {
		t.Fatalf("filled must stay FILLED, got %s", got)
	}
}

func TestCancel_CancelledIsIdempotent(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-cancelled-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusCancelled, 0, 100)

	for i := 0; i < 3; i++ {
		if err := cancelWithValidSig(t, entry, id, maker); err != nil {
			t.Fatalf("repeat cancel %d: %v", i, err)
		}
	}
	if port.calls[id] != 3 {
		t.Fatalf("repeat cancel must attempt idempotent release each time, got %d", port.calls[id])
	}
	if port.release[id] != 1 {
		t.Fatalf("release must be effective only once, got %d", port.release[id])
	}
	if got := port.statusOf(id); got != OrderStatusCancelled {
		t.Fatalf("status must stay CANCELLED, got %s", got)
	}
}

func TestCancel_NotFoundAndNotOwned(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	other := common.HexToAddress("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	id := "cancel-iso-1"

	if err := cancelWithValidSig(t, entry, id, maker); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("want ErrOrderNotFound, got %v", err)
	}
	port.orders[id] = stubStored(id, other.Hex(), OrderStatusOpen, 0, 100)
	port.inBook[id] = true
	if err := cancelWithValidSig(t, entry, id, maker); !errors.Is(err, ErrOrderNotOwned) {
		t.Fatalf("want ErrOrderNotOwned, got %v", err)
	}
	if got := port.statusOf(id); got != OrderStatusOpen {
		t.Fatalf("other user's order must not change, got %s", got)
	}
	if port.calls[id] != 0 {
		t.Fatal("other user's order must not release margin")
	}
}

func TestCancel_ClaimedIsInProgress(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-claimed-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusClaimed, 0, 100)
	port.inBook[id] = true

	if err := cancelWithValidSig(t, entry, id, maker); !errors.Is(err, ErrOrderInProgress) {
		t.Fatalf("want ErrOrderInProgress, got %v", err)
	}
	if got := port.statusOf(id); got != OrderStatusClaimed {
		t.Fatalf("in-progress order must not change, got %s", got)
	}
	if port.calls[id] != 0 {
		t.Fatal("in-progress order must not release margin")
	}
}

func TestCancel_BookMissingIsUncertain(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-gone-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusOpen, 0, 100)

	if err := cancelWithValidSig(t, entry, id, maker); !errors.Is(err, ErrOrderStateUnavailable) {
		t.Fatalf("want ErrOrderStateUnavailable, got %v", err)
	}
	if got := port.statusOf(id); got != OrderStatusOpen {
		t.Fatalf("uncertain cancel must not change db status, got %s", got)
	}
	if port.calls[id] != 0 {
		t.Fatal("uncertain cancel must not release margin")
	}
}

func TestCancel_PersistFailureLeavesNoSideEffects(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-persist-fail-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusOpen, 0, 100)
	port.inBook[id] = true
	port.commitFn = func(ctx context.Context, id string) (int64, error) {
		return 0, errors.New("postgres down")
	}

	if err := cancelWithValidSig(t, entry, id, maker); err == nil {
		t.Fatal("persist failure must return error")
	}
	if !port.IsInBook(id) {
		t.Fatal("book must stay unchanged when cancel event cannot be persisted")
	}
	if port.calls[id] != 0 {
		t.Fatal("persist failure must not release margin")
	}
	if got := port.statusOf(id); got != OrderStatusOpen {
		t.Fatalf("status must stay OPEN, got %s", got)
	}
}

func TestCancel_ReleaseFailureKeepsCancelFact(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-release-fail-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusOpen, 0, 100)
	port.inBook[id] = true
	port.releaseErr = errors.New("release down")
	port.commitFn = func(ctx context.Context, id string) (int64, error) {
		o := port.orders[id]
		o.Status = OrderStatusCancelled
		port.orders[id] = o
		return 0, nil
	}

	err := cancelWithValidSig(t, entry, id, maker)
	if !errors.Is(err, ErrCancelReleasePending) {
		t.Fatalf("want ErrCancelReleasePending, got %v", err)
	}
	if got := port.statusOf(id); got != OrderStatusCancelled {
		t.Fatalf("cancel fact must be preserved, got %s", got)
	}
}

func TestCancel_ConcurrentSameOrderIsIdempotent(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-conc-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusOpen, 0, 100)
	port.inBook[id] = true

	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = cancelWithValidSig(t, entry, id, maker)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: %v", i, err)
		}
	}
	if got := port.statusOf(id); got != OrderStatusCancelled {
		t.Fatalf("final status must be CANCELLED, got %s", got)
	}
	if port.release[id] != 1 {
		t.Fatalf("concurrent cancel must release margin exactly once, got %d", port.release[id])
	}
}

func TestCancel_ConcurrentWithMatchOnlyOneWins(t *testing.T) {
	port := newStubCancelPort()
	entry := newCancelEntry(port)
	maker := common.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	id := "cancel-vs-match-1"
	port.orders[id] = stubStored(id, maker.Hex(), OrderStatusOpen, 0, 100)
	port.inBook[id] = true

	// 模拟 Match 先取得生命周期锁并完全成交：Cancel 只能看到 FILLED。
	locker := entry.locker.(*mutexLocker)
	locker.LockOrderLifecycle()
	o := port.orders[id]
	o.Status = OrderStatusFilled
	o.FilledQty = o.Qty
	port.orders[id] = o
	delete(port.inBook, id)
	locker.UnlockOrderLifecycle()

	if err := cancelWithValidSig(t, entry, id, maker); !errors.Is(err, ErrAlreadySettled) {
		t.Fatalf("want ErrAlreadySettled after fill, got %v", err)
	}
	if got := port.statusOf(id); got != OrderStatusFilled {
		t.Fatalf("FILLED must stay FILLED, got %s", got)
	}
	if port.calls[id] != 0 {
		t.Fatal("filled order must not release margin")
	}
}
