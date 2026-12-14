package network

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"

	"github.com/holiman/uint256"
	"github.com/mezonai/mmn/block"
	"github.com/mezonai/mmn/db"
	"github.com/mezonai/mmn/ledger"
	"github.com/mezonai/mmn/monitoring"
	"github.com/mezonai/mmn/poh"
	pb "github.com/mezonai/mmn/proto"
	"github.com/mezonai/mmn/store"
	"github.com/mezonai/mmn/transaction"
	"github.com/mezonai/mmn/types"
	"github.com/mezonai/mmn/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var initNetworkMetricsOnce sync.Once

func newTestGRPCServer(t *testing.T) (*server, store.BlockStore) {
	t.Helper()
	initNetworkMetricsOnce.Do(func() {
		monitoring.InitMetrics()
	})

	provider, err := db.NewLevelDBProvider(t.TempDir())
	if err != nil {
		t.Fatalf("NewLevelDBProvider failed: %v", err)
	}
	t.Cleanup(func() {
		_ = provider.Close()
	})

	accStore, _ := store.NewGenericAccountStore(provider)
	txStore, _ := store.NewGenericTxStore(provider)
	txMetaStore, _ := store.NewGenericTxMetaStore(provider)
	bs, err := store.NewGenericBlockStore(provider, txStore, txMetaStore, accStore, nil)
	if err != nil {
		t.Fatalf("NewGenericBlockStore failed: %v", err)
	}
	ld := ledger.NewLedger(bs, txStore, txMetaStore, accStore, nil, nil)

	srv := &server{
		ledger:     ld,
		blockStore: bs,
	}
	return srv, bs
}

func seedSparseBlocks(t *testing.T, bs store.BlockStore) {
	t.Helper()

	// Slot 0: genesis
	h0 := sha256.Sum256([]byte("slot0"))
	g := block.AssembleBlock(0, [32]byte{}, "genesis", []poh.Entry{poh.NewTickEntry(1, h0)})
	if err := bs.AddBlockPending(g); err != nil {
		t.Fatalf("add genesis: %v", err)
	}
	if err := bs.FinalizeBlock(utils.BroadcastedBlockToBlock(g), nil, nil, nil); err != nil {
		t.Fatalf("finalize genesis: %v", err)
	}

	// Slot 1: empty (not persisted)
	h1 := sha256.Sum256(h0[:])
	e1 := block.AssembleBlock(1, h0, "leader", []poh.Entry{poh.NewTickEntry(1, h1)})
	if err := bs.AddBlockPending(e1); err != nil {
		t.Fatalf("add slot 1: %v", err)
	}
	if err := bs.FinalizeBlock(utils.BroadcastedBlockToBlock(e1), nil, nil, nil); err != nil {
		t.Fatalf("finalize slot 1: %v", err)
	}

	// Slot 2: non-empty (persisted)
	tx := &transaction.Transaction{
		Type:      transaction.TxTypeTransferByKey,
		Sender:    "alice",
		Recipient: "bob",
		Amount:    uint256.NewInt(500),
		Timestamp: 1700000000002,
		Nonce:     1,
	}
	h2Tx := sha256.Sum256(h1[:])
	h2Tick := sha256.Sum256(h2Tx[:])
	b2 := block.AssembleBlock(2, h1, "leader", []poh.Entry{
		poh.NewTxEntry(1, h2Tx, []*transaction.Transaction{tx}),
		poh.NewTickEntry(1, h2Tick),
	})
	if err := bs.AddBlockPending(b2); err != nil {
		t.Fatalf("add slot 2: %v", err)
	}
	txMetas := map[string]*types.TransactionMeta{
		tx.Hash(): types.NewTxMeta(tx, 2, b2.HashString(), types.TxStatusSuccess, ""),
	}
	if err := bs.FinalizeBlock(utils.BroadcastedBlockToBlock(b2), txMetas, nil, nil); err != nil {
		t.Fatalf("finalize slot 2: %v", err)
	}

	// Slot 3: empty (not persisted, tip)
	h3 := sha256.Sum256(h2Tick[:])
	e3 := block.AssembleBlock(3, h2Tick, "leader", []poh.Entry{poh.NewTickEntry(1, h3)})
	if err := bs.AddBlockPending(e3); err != nil {
		t.Fatalf("add slot 3: %v", err)
	}
	if err := bs.FinalizeBlock(utils.BroadcastedBlockToBlock(e3), nil, nil, nil); err != nil {
		t.Fatalf("finalize slot 3: %v", err)
	}
}

func TestGetBlockByNumber_OmitsFinalizedEmptySlots(t *testing.T) {
	srv, bs := newTestGRPCServer(t)
	seedSparseBlocks(t, bs)

	resp, err := srv.GetBlockByNumber(context.Background(), &pb.GetBlockByNumberRequest{
		BlockNumbers: []uint64{0, 1, 2, 3},
	})
	if err != nil {
		t.Fatalf("GetBlockByNumber returned unexpected error: %v", err)
	}
	if len(resp.Blocks) != 2 {
		t.Fatalf("expected 2 blocks (slots 0 and 2), got %d", len(resp.Blocks))
	}
	if resp.Blocks[0].Slot != 0 || resp.Blocks[1].Slot != 2 {
		t.Fatalf("expected slots [0, 2], got [%d, %d]", resp.Blocks[0].Slot, resp.Blocks[1].Slot)
	}
	if len(resp.Blocks[1].TransactionData) != 1 {
		t.Fatalf("expected 1 transaction in slot 2, got %d", len(resp.Blocks[1].TransactionData))
	}
}

func TestGetBlockByNumber_AllEmptyFinalizedRangeReturnsEmptySlice(t *testing.T) {
	srv, bs := newTestGRPCServer(t)
	seedSparseBlocks(t, bs)

	resp, err := srv.GetBlockByNumber(context.Background(), &pb.GetBlockByNumberRequest{
		BlockNumbers: []uint64{1, 3},
	})
	if err != nil {
		t.Fatalf("GetBlockByNumber returned unexpected error for finalized empty slots: %v", err)
	}
	if len(resp.Blocks) != 0 {
		t.Fatalf("expected 0 blocks, got %d", len(resp.Blocks))
	}
}

func TestGetBlockByNumber_ReturnsNotFoundForFutureSlot(t *testing.T) {
	srv, bs := newTestGRPCServer(t)
	seedSparseBlocks(t, bs)

	_, err := srv.GetBlockByNumber(context.Background(), &pb.GetBlockByNumberRequest{
		BlockNumbers: []uint64{2, 4}, // slot 4 > latestFinalized (3)
	})
	if err == nil {
		t.Fatalf("expected NotFound error for future slot 4")
	}
	if st, ok := status.FromError(err); !ok || st.Code() != codes.NotFound {
		t.Fatalf("expected codes.NotFound, got %v", err)
	}
}

func TestGetBlockByRange_SkipsFinalizedEmptySlotsWithoutErrors(t *testing.T) {
	srv, bs := newTestGRPCServer(t)
	seedSparseBlocks(t, bs)

	resp, err := srv.GetBlockByRange(context.Background(), &pb.GetBlockByRangeRequest{
		FromSlot: 0,
		ToSlot:   3,
	})
	if err != nil {
		t.Fatalf("GetBlockByRange failed: %v", err)
	}
	if len(resp.Blocks) != 2 || resp.TotalBlocks != 2 {
		t.Fatalf("expected 2 blocks, got len=%d total=%d", len(resp.Blocks), resp.TotalBlocks)
	}
	if len(resp.Errors) != 0 {
		t.Fatalf("expected 0 errors for finalized empty slots, got %v", resp.Errors)
	}

	// Range extending beyond latestFinalized should report error only for future slot 4
	respFuture, err := srv.GetBlockByRange(context.Background(), &pb.GetBlockByRangeRequest{
		FromSlot: 1,
		ToSlot:   4,
	})
	if err != nil {
		t.Fatalf("GetBlockByRange failed: %v", err)
	}
	if len(respFuture.Blocks) != 1 || respFuture.Blocks[0].Slot != 2 {
		t.Fatalf("expected only slot 2, got %+v", respFuture.Blocks)
	}
	if len(respFuture.Errors) != 1 {
		t.Fatalf("expected 1 error for future slot 4, got %v", respFuture.Errors)
	}
}

func TestGetBlockByNumber_PreservesNonSequentialRequestOrder(t *testing.T) {
	srv, bs := newTestGRPCServer(t)
	seedSparseBlocks(t, bs)

	resp, err := srv.GetBlockByNumber(context.Background(), &pb.GetBlockByNumberRequest{
		BlockNumbers: []uint64{3, 2, 1, 0},
	})
	if err != nil {
		t.Fatalf("GetBlockByNumber returned unexpected error: %v", err)
	}
	if len(resp.Blocks) != 2 {
		t.Fatalf("expected 2 blocks (slots 2 and 0), got %d", len(resp.Blocks))
	}
	if resp.Blocks[0].Slot != 2 || resp.Blocks[1].Slot != 0 {
		t.Fatalf("expected requested order [2, 0], got [%d, %d]", resp.Blocks[0].Slot, resp.Blocks[1].Slot)
	}
}
