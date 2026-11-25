package service

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/ethereum/go-ethereum/common"
)

// seedOrder 直接写一行订单，用于只读查询验收（不经过下单入口）。
func seedOrder(t *testing.T, env *formalPGEnv, id, user, side, status, price, qty, filled string, createdAt time.Time) {
	t.Helper()
	if _, err := env.db.ExecContext(context.Background(), `
		INSERT INTO orders (id, user_addr, side, price, qty, status, expiry, original_qty, filled_qty, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$5,$8,$9)`,
		id, common.HexToAddress(user).Hex(), side, price, qty, status,
		time.Now().Add(time.Hour).Unix(), filled, createdAt); err != nil {
		t.Fatalf("seed order %s: %v", id, err)
	}
}

func TestOrderQueryPG_UserIsolationAndFilters(t *testing.T) {
	env := newFormalPGEnv(t)
	ctx := context.Background()
	userA := "0xAa00000000000000000000000000000000000001"
	userB := "0xBb00000000000000000000000000000000000002"
	now := time.Now().UTC()

	seedOrder(t, env, env.id("iso-a-open"), userA, "buy", "OPEN", "100", "10", "0", now.Add(-3*time.Minute))
	seedOrder(t, env, env.id("iso-a-cancel"), userA, "buy", "CANCELLED", "100", "5", "0", now.Add(-2*time.Minute))
	seedOrder(t, env, env.id("iso-a-partial"), userA, "sell", "PARTIAL", "100", "10", "4", now.Add(-time.Minute))
	seedOrder(t, env, env.id("iso-b-open"), userB, "buy", "OPEN", "100", "7", "0", now)

	listA, next, err := env.query.ListUserOrders(ctx, userA, "", "", 0)
	if err != nil {
		t.Fatalf("list A: %v", err)
	}
	if len(listA) != 3 || next != "" {
		t.Fatalf("A expect 3 orders no cursor, got %d %q", len(listA), next)
	}
	for _, o := range listA {
		if !strings.EqualFold(o.UserAddr, userA) {
			t.Fatalf("leaked order %s for %s", o.OrderID, o.UserAddr)
		}
		if o.OrderID == env.id("iso-b-open") {
			t.Fatal("user A must never see user B orders")
		}
	}
	var partial *types.OrderView
	for i := range listA {
		if listA[i].OrderID == env.id("iso-a-partial") {
			partial = &listA[i]
		}
	}
	if partial == nil || partial.FilledQty != "4" || partial.RemainingQty != "6" {
		t.Fatalf("partial order derived quantities wrong: %+v", partial)
	}

	openOnly, _, err := env.query.ListUserOrders(ctx, userA, "OPEN", "", 0)
	if err != nil {
		t.Fatalf("filter OPEN: %v", err)
	}
	if len(openOnly) != 1 || openOnly[0].OrderID != env.id("iso-a-open") {
		t.Fatalf("OPEN filter got %+v", openOnly)
	}
	if _, _, err := env.query.ListUserOrders(ctx, userA, "BOGUS", "", 0); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid status: want ErrInvalidRequest, got %v", err)
	}
	if _, _, err := env.query.ListUserOrders(ctx, "0xnothex", "", "", 0); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid user: want ErrInvalidRequest, got %v", err)
	}

	got, err := env.query.GetOrder(ctx, env.id("iso-a-open"), userA)
	if err != nil || got.OrderID != env.id("iso-a-open") {
		t.Fatalf("get own order: %+v err=%v", got, err)
	}
	if _, err := env.query.GetOrder(ctx, env.id("iso-b-open"), userA); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("cross-user get: want ErrOrderNotFound, got %v", err)
	}
	if _, err := env.query.GetOrder(ctx, env.id("iso-missing"), userA); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("missing order: want ErrOrderNotFound, got %v", err)
	}
}

func TestOrderQueryPG_CursorPagination(t *testing.T) {
	env := newFormalPGEnv(t)
	ctx := context.Background()
	user := "0xCc00000000000000000000000000000000000003"
	now := time.Now().UTC()
	for i := 0; i < 5; i++ {
		seedOrder(t, env, env.id("page-"+strconv.Itoa(i)), user, "buy", "OPEN", "100", "10", "0", now.Add(time.Duration(i-5)*time.Minute))
	}

	first, next, err := env.query.ListUserOrders(ctx, user, "", "", 2)
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(first) != 2 || next == "" {
		t.Fatalf("page1 expect 2 rows + cursor, got %d %q", len(first), next)
	}
	second, next2, err := env.query.ListUserOrders(ctx, user, "", next, 2)
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	if len(second) != 2 || next2 == "" {
		t.Fatalf("page2 expect 2 rows + cursor, got %d %q", len(second), next2)
	}
	third, next3, err := env.query.ListUserOrders(ctx, user, "", next2, 2)
	if err != nil {
		t.Fatalf("page3: %v", err)
	}
	if len(third) != 1 || next3 != "" {
		t.Fatalf("page3 expect 1 row no cursor, got %d %q", len(third), next3)
	}
	seen := map[string]bool{}
	for _, o := range append(append(first, second...), third...) {
		if seen[o.OrderID] {
			t.Fatalf("pagination duplicated %s", o.OrderID)
		}
		seen[o.OrderID] = true
	}
	if len(seen) != 5 {
		t.Fatalf("pagination must cover all 5 rows, got %d", len(seen))
	}
	if _, _, err := env.query.ListUserOrders(ctx, user, "", "not-base64", 2); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("bad cursor: want ErrInvalidCursor, got %v", err)
	}
}

func TestOrderQueryPG_FillsAndSettlement(t *testing.T) {
	env := newFormalPGEnv(t)
	ctx := context.Background()
	maker := "0xdd00000000000000000000000000000000000004"
	taker := "0xee00000000000000000000000000000000000005"
	makerID := env.id("fill-mk")
	takerID := env.id("fill-tk")

	var fillID int64
	if err := env.db.QueryRowContext(ctx, `
		INSERT INTO fills (maker_order_id, taker_order_id, price, qty, maker_user, taker_user, symbol, price_scale, fill_event_id)
		VALUES ($1,$2,'100','4',$3,$4,'BTC-PERP',100000000,$5) RETURNING id`,
		makerID, takerID, common.HexToAddress(maker).Hex(), common.HexToAddress(taker).Hex(),
		env.id("fill-event-1")).Scan(&fillID); err != nil {
		t.Fatalf("seed fill: %v", err)
	}

	makerFills, _, err := env.query.ListUserFills(ctx, maker, "", "", 0)
	if err != nil {
		t.Fatalf("maker fills: %v", err)
	}
	if len(makerFills) != 1 || makerFills[0].MakerOrderID != makerID || makerFills[0].TakerOrderID != takerID {
		t.Fatalf("maker fills mismatch: %+v", makerFills)
	}
	if makerFills[0].Qty != "4" || makerFills[0].SettledAt != nil {
		t.Fatalf("maker fill fields mismatch: %+v", makerFills[0])
	}

	takerByOrder, _, err := env.query.ListUserFills(ctx, taker, takerID, "", 0)
	if err != nil {
		t.Fatalf("taker fills by order: %v", err)
	}
	if len(takerByOrder) != 1 {
		t.Fatalf("taker fill filter got %d rows", len(takerByOrder))
	}

	byOrder, err := env.query.FillsByOrder(ctx, makerID)
	if err != nil {
		t.Fatalf("fills by order: %v", err)
	}
	if len(byOrder) != 1 || byOrder[0].Qty != "4" {
		t.Fatalf("FillsByOrder mismatch: %+v", byOrder)
	}

	settlement, err := env.query.GetFillSettlement(ctx, fillID)
	if err != nil {
		t.Fatalf("settlement: %v", err)
	}
	if settlement.FillID != fillID || settlement.Settled {
		t.Fatalf("unsolicited settlement result: %+v", settlement)
	}
	if settlement.Status != "UNKNOWN" && settlement.Status != "PENDING" {
		t.Fatalf("unsettled fill status must be UNKNOWN/PENDING, got %s", settlement.Status)
	}
	if _, err := env.query.GetFillSettlement(ctx, 0); !errors.Is(err, ErrFillNotFound) {
		t.Fatalf("invalid fill id: want ErrFillNotFound, got %v", err)
	}
	if _, err := env.query.GetFillSettlement(ctx, 1<<62); !errors.Is(err, ErrFillNotFound) {
		t.Fatalf("missing fill: want ErrFillNotFound, got %v", err)
	}
}
