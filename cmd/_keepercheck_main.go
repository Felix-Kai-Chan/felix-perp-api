package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/chantrumps/felix-perp-api/pkg/keeper"
)

func main() {
	rpc := os.Getenv("RPC_URL")
	dex := common.HexToAddress("0xf73f9512fCc544F1671670ea79e4Bed5B5c03365")
	src, err := keeper.NewSource(rpc, dex)
	if err != nil { panic(err) }
	defer src.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	head, err := src.LatestBlock(ctx)
	if err != nil { panic(err) }
	fmt.Printf("head block = %d\n", head)

	// 扫最近 50000 块验证能拿到事件
	from := uint64(0)
	if head > 50000 { from = head - 50000 }
	fmt.Printf("scan range = [%d, %d]\n", from, head)
	sum, err := src.ProfitSummary(ctx, from, head, common.Address{})
	if err != nil { fmt.Printf("ProfitSummary error: %v\n", err); return }
	fmt.Printf("total_reward=%s count=%d by_keeper=%v last_block=%d\n",
		sum.TotalReward, sum.Count, sum.ByKeeper, sum.LastBlock)

	evs, err := src.ListLiquidated(ctx, from, head, 10, common.Address{}, common.Address{}, common.Address{})
	if err != nil { fmt.Printf("ListLiquidated error: %v\n", err); return }
	fmt.Printf("liquidated events (latest 10): %d\n", len(evs))
	for _, e := range evs {
		fmt.Printf("  block=%d keeper=%s reward=%s user=%s\n", e.BlockNumber, e.Keeper, e.KeeperReward, e.User)
	}
}
