package store

import (
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"testing"

	"github.com/holiman/uint256"
	"github.com/mezonai/mmn/block"
	"github.com/mezonai/mmn/db"
	"github.com/mezonai/mmn/jsonx"
	"github.com/mezonai/mmn/monitoring"
	"github.com/mezonai/mmn/poh"
	"github.com/mezonai/mmn/transaction"
	"github.com/mezonai/mmn/types"
	"github.com/mezonai/mmn/utils"
)

var initStoreMetricsOnce sync.Once

func initTestStoreMetrics() {
	initStoreMetricsOnce.Do(func() {
		monitoring.InitMetrics()
	})
}

func newTestStores(t *testing.T) (db.DatabaseProvider, BlockStore, TxStore, TxMetaStore, AccountStore) {
	t.Helper()
	initTestStoreMetrics()

	dir := t.TempDir()
	provider, err := db.NewLevelDBProvider(dir)
	if err != nil {
		t.Fatalf("NewLevelDBProvider failed: %v", err)
	}
	t.Cleanup(func() {
		_ = provider.Close()
	})

	accStore, err := NewGenericAccountStore(provider)
	if err != nil {
		t.Fatalf("NewGenericAccountStore failed: %v", err)
	}
	txStore, err := NewGenericTxStore(provider)
	if err != nil {
		t.Fatalf("NewGenericTxStore failed: %v", err)
	}
	txMetaStore, err := NewGenericTxMetaStore(provider)
	if err != nil {
		t.Fatalf("NewGenericTxMetaStore failed: %v", err)
	}
	blkStore, err := NewGenericBlockStore(provider, txStore, txMetaStore, accStore, nil)
	if err != nil {
		t.Fatalf("NewGenericBlockStore failed: %v", err)
	}
	return provider, blkStore, txStore, txMetaStore, accStore
}

func makeTickBlock(slot uint64, prevHash [32]byte) *block.BroadcastedBlock {
	entryHash := sha256.Sum256(append(prevHash[:], byte(slot)))
	entries := []poh.Entry{poh.NewTickEntry(1, entryHash)}
	return block.AssembleBlock(slot, prevHash, "leader-1", entries)
}

func makeTxBlock(slot uint64, prevHash [32]byte) (*block.BroadcastedBlock, *transaction.Transaction) {
	tx := &transaction.Transaction{
		Type:      transaction.TxTypeTransferByKey,
		Sender:    "sender-addr",
		Recipient: "recipient-addr",
		Amount:    uint256.NewInt(100),
		Timestamp: 1700000000000 + slot,
		Nonce:     slot,
	}
	txEntryHash := sha256.Sum256(append(prevHash[:], byte(slot)))
	tickEntryHash := sha256.Sum256(txEntryHash[:])
	entries := []poh.Entry{
		poh.NewTxEntry(1, txEntryHash, []*transaction.Transaction{tx}),
		poh.NewTickEntry(1, tickEntryHash),
	}
	return block.AssembleBlock(slot, prevHash, "leader-1", entries), tx
}

func TestEmptyBlock_NotPersistedToDB_AndPoHHashSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	initTestStoreMetrics()

	provider, err := db.NewLevelDBProvider(dir)
	if err != nil {
		t.Fatalf("NewLevelDBProvider failed: %v", err)
	}
	accStore, _ := NewGenericAccountStore(provider)
	txStore, _ := NewGenericTxStore(provider)
	txMetaStore, _ := NewGenericTxMetaStore(provider)
	bs, err := NewGenericBlockStore(provider, txStore, txMetaStore, accStore, nil)
	if err != nil {
		t.Fatalf("NewGenericBlockStore failed: %v", err)
	}

	// 1. Genesis (slot 0) MUST be persisted even though it has 0 transactions.
	genesis := makeTickBlock(0, [32]byte{})
	if err := bs.AddBlockPending(genesis); err != nil {
		t.Fatalf("AddBlockPending(genesis) failed: %v", err)
	}
	if err := bs.FinalizeBlock(utils.BroadcastedBlockToBlock(genesis), nil, nil, nil); err != nil {
		t.Fatalf("FinalizeBlock(genesis) failed: %v", err)
	}
	if exists, _ := provider.Has(slotToBlockKey(0)); !exists {
		t.Fatalf("expected genesis block at slot 0 to be persisted in DB")
	}

	// 2. Empty block at slot 1 MUST NOT be persisted to DB, but MUST be visible in-memory.
	empty1 := makeTickBlock(1, genesis.LastEntryHash())
	if err := bs.AddBlockPending(empty1); err != nil {
		t.Fatalf("AddBlockPending(empty1) failed: %v", err)
	}
	if !bs.HasCompleteBlock(1) {
		t.Fatalf("expected HasCompleteBlock(1) to be true from RAM cache")
	}
	if bs.Block(1) == nil {
		t.Fatalf("expected Block(1) to be retrievable from RAM cache")
	}
	if exists, _ := provider.Has(slotToBlockKey(1)); exists {
		t.Fatalf("expected empty block at slot 1 NOT to be persisted in DB")
	}

	if err := bs.FinalizeBlock(utils.BroadcastedBlockToBlock(empty1), nil, nil, nil); err != nil {
		t.Fatalf("FinalizeBlock(empty1) failed: %v", err)
	}
	if !bs.IsApplied(1) {
		t.Fatalf("expected IsApplied(1) to be true from RAM cache")
	}
	if exists, _ := provider.Has(slotToBlockKey(1)); exists {
		t.Fatalf("expected finalized empty block at slot 1 NOT to be persisted in DB")
	}
	if exists, _ := provider.Has(slotToFinalizedKey(1)); exists {
		t.Fatalf("expected finalized marker for empty slot 1 NOT to be persisted in DB")
	}
	if bs.GetLatestFinalizedSlot() != 1 {
		t.Fatalf("expected latestFinalized=1, got %d", bs.GetLatestFinalizedSlot())
	}

	// 3. Non-empty block at slot 2 MUST be persisted to DB.
	txBlk2, tx := makeTxBlock(2, empty1.LastEntryHash())
	if err := bs.AddBlockPending(txBlk2); err != nil {
		t.Fatalf("AddBlockPending(txBlk2) failed: %v", err)
	}
	txMetas := map[string]*types.TransactionMeta{
		tx.Hash(): types.NewTxMeta(tx, 2, txBlk2.HashString(), types.TxStatusSuccess, ""),
	}
	if err := bs.FinalizeBlock(utils.BroadcastedBlockToBlock(txBlk2), txMetas, nil, nil); err != nil {
		t.Fatalf("FinalizeBlock(txBlk2) failed: %v", err)
	}
	if exists, _ := provider.Has(slotToBlockKey(2)); !exists {
		t.Fatalf("expected non-empty block at slot 2 to be persisted in DB")
	}

	// 4. Empty block at slot 3 (tip is empty).
	empty3 := makeTickBlock(3, txBlk2.LastEntryHash())
	if err := bs.AddBlockPending(empty3); err != nil {
		t.Fatalf("AddBlockPending(empty3) failed: %v", err)
	}
	if err := bs.FinalizeBlock(utils.BroadcastedBlockToBlock(empty3), nil, nil, nil); err != nil {
		t.Fatalf("FinalizeBlock(empty3) failed: %v", err)
	}

	// 5. GetBatch reads DB-only: should return slots 0 and 2, omitting RAM-cached empty slots 1 and 3.
	batchMap, err := bs.GetBatch([]uint64{0, 1, 2, 3})
	if err != nil {
		t.Fatalf("GetBatch failed: %v", err)
	}
	if len(batchMap) != 2 || batchMap[0] == nil || batchMap[2] == nil {
		t.Fatalf("expected GetBatch to return only persisted slots {0, 2}, got %v", batchMap)
	}

	// 6. IterateBlocks returns only persisted slots in range.
	var iterated []uint64
	if err := bs.IterateBlocks(1, 3, func(b *block.Block) bool {
		iterated = append(iterated, b.Slot)
		return true
	}); err != nil {
		t.Fatalf("IterateBlocks failed: %v", err)
	}
	if len(iterated) != 1 || iterated[0] != 2 {
		t.Fatalf("expected IterateBlocks(1, 3) to return [2], got %v", iterated)
	}

	// 7. Simulate node restart (close & reopen DB): latestFinalized=3 and PoH seed hash must survive!
	_ = provider.Close()

	provider2, err := db.NewLevelDBProvider(dir)
	if err != nil {
		t.Fatalf("reopen LevelDBProvider failed: %v", err)
	}
	defer func() { _ = provider2.Close() }()

	accStore2, _ := NewGenericAccountStore(provider2)
	txStore2, _ := NewGenericTxStore(provider2)
	txMetaStore2, _ := NewGenericTxMetaStore(provider2)
	bs2, err := NewGenericBlockStore(provider2, txStore2, txMetaStore2, accStore2, nil)
	if err != nil {
		t.Fatalf("reopen NewGenericBlockStore failed: %v", err)
	}

	if bs2.GetLatestFinalizedSlot() != 3 {
		t.Fatalf("after restart expected latestFinalized=3, got %d", bs2.GetLatestFinalizedSlot())
	}
	if bs2.GetLatestStoreSlot() != 3 {
		t.Fatalf("after restart expected latestStore=3, got %d", bs2.GetLatestStoreSlot())
	}
	boundary, ok := bs2.LastEntryInfoAtSlot(3)
	if !ok {
		t.Fatalf("after restart expected LastEntryInfoAtSlot(3) to succeed via persisted latest_finalized_hash")
	}
	if boundary.Hash != empty3.LastEntryHash() {
		t.Fatalf("after restart PoH seed hash mismatch: got %x, want %x", boundary.Hash, empty3.LastEntryHash())
	}
}

func TestCleanupOldSlotLocks_PrunesEmptyBlockCache(t *testing.T) {
	_, bs, _, _, _ := newTestStores(t)
	gbs := bs.(*GenericBlockStore)

	prevHash := [32]byte{}
	for slot := uint64(1); slot <= 15; slot++ {
		blk := makeTickBlock(slot, prevHash)
		if err := bs.AddBlockPending(blk); err != nil {
			t.Fatalf("AddBlockPending(%d) failed: %v", slot, err)
		}
		if err := bs.FinalizeBlock(utils.BroadcastedBlockToBlock(blk), nil, nil, nil); err != nil {
			t.Fatalf("FinalizeBlock(%d) failed: %v", slot, err)
		}
		prevHash = blk.LastEntryHash()
	}

	// Keep only the last 5 slots (threshold = 15 - 5 = 10 -> slots 1..9 pruned)
	gbs.CleanupOldSlotLocks(5)

	if bs.HasCompleteBlock(5) {
		t.Fatalf("expected slot 5 to be evicted from RAM cache")
	}
	if bs.IsApplied(5) {
		t.Fatalf("expected slot 5 finalized marker to be evicted from RAM cache")
	}
	if !bs.HasCompleteBlock(12) {
		t.Fatalf("expected slot 12 to remain in RAM cache")
	}
}

func TestAdvanceLatestFinalized(t *testing.T) {
	_, bs, _, _, _ := newTestStores(t)

	seedHash := sha256.Sum256([]byte("poh-tip-100"))
	if err := bs.AdvanceLatestFinalized(100, seedHash); err != nil {
		t.Fatalf("AdvanceLatestFinalized failed: %v", err)
	}
	if bs.GetLatestFinalizedSlot() != 100 {
		t.Fatalf("expected latestFinalized=100, got %d", bs.GetLatestFinalizedSlot())
	}
	boundary, ok := bs.LastEntryInfoAtSlot(100)
	if !ok || boundary.Hash != seedHash {
		t.Fatalf("expected boundary hash %x, got ok=%v hash=%x", seedHash, ok, boundary.Hash)
	}
}

func TestPruneEmptyBlocks_DryRunAndApply_PreservesGenesisTxBlocksAndTipHash(t *testing.T) {
	provider, _, _, _, _ := newTestStores(t)

	// Seed a legacy DB where empty blocks at slots 1 and 3 WERE persisted (and latest_finalized_hash was NOT saved).
	genesis := utils.BroadcastedBlockToBlock(makeTickBlock(0, [32]byte{}))
	empty1 := utils.BroadcastedBlockToBlock(makeTickBlock(1, genesis.LastEntryHash()))
	txBlk2Raw, _ := makeTxBlock(2, empty1.LastEntryHash())
	txBlk2 := utils.BroadcastedBlockToBlock(txBlk2Raw)
	empty3 := utils.BroadcastedBlockToBlock(makeTickBlock(3, txBlk2.LastEntryHash()))

	for _, b := range []*block.Block{genesis, empty1, txBlk2, empty3} {
		b.Status = block.BlockFinalized
		val, err := jsonx.Marshal(b)
		if err != nil {
			t.Fatalf("marshal block %d: %v", b.Slot, err)
		}
		if err := provider.Put(slotToBlockKey(b.Slot), val); err != nil {
			t.Fatalf("put block %d: %v", b.Slot, err)
		}
		if err := provider.Put(slotToFinalizedKey(b.Slot), []byte{1}); err != nil {
			t.Fatalf("put finalized %d: %v", b.Slot, err)
		}
	}
	latestBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(latestBytes, 3)
	if err := provider.Put([]byte(PrefixBlockMeta+BlockMetaKeyLatestFinalized), latestBytes); err != nil {
		t.Fatalf("put latest_finalized: %v", err)
	}

	// 1. Dry-run should report 2 prunable blocks without modifying DB.
	dryStats, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: true, BatchSize: 2})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks(dry-run) failed: %v", err)
	}
	if dryStats.Scanned != 4 || dryStats.Pruned != 2 || dryStats.Kept != 2 || !dryStats.SavedLatestHash {
		t.Fatalf("unexpected dry-run stats: %+v", dryStats)
	}
	if exists, _ := provider.Has(slotToBlockKey(1)); !exists {
		t.Fatalf("dry-run must not delete slot 1")
	}

	// 2. Real prune should delete slots 1 and 3, keep slots 0 and 2, and persist latest_finalized_hash for slot 3.
	stats, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: false, BatchSize: 1})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks failed: %v", err)
	}
	if stats.Scanned != 4 || stats.Pruned != 2 || stats.Kept != 2 || !stats.SavedLatestHash {
		t.Fatalf("unexpected prune stats: %+v", stats)
	}

	if exists, _ := provider.Has(slotToBlockKey(0)); !exists {
		t.Fatalf("expected genesis slot 0 to be kept")
	}
	if exists, _ := provider.Has(slotToBlockKey(2)); !exists {
		t.Fatalf("expected non-empty slot 2 to be kept")
	}
	for _, prunedSlot := range []uint64{1, 3} {
		if exists, _ := provider.Has(slotToBlockKey(prunedSlot)); exists {
			t.Fatalf("expected empty slot %d block key to be deleted", prunedSlot)
		}
		if exists, _ := provider.Has(slotToFinalizedKey(prunedSlot)); exists {
			t.Fatalf("expected empty slot %d finalized key to be deleted", prunedSlot)
		}
	}

	savedHash, err := provider.Get([]byte(PrefixBlockMeta + BlockMetaKeyLatestFinalizedHash))
	if err != nil || len(savedHash) != 32 {
		t.Fatalf("expected latest_finalized_hash to be saved, got len=%d err=%v", len(savedHash), err)
	}
	var gotHash [32]byte
	copy(gotHash[:], savedHash)
	if gotHash != empty3.LastEntryHash() {
		t.Fatalf("saved latest_finalized_hash mismatch: got %x want %x", gotHash, empty3.LastEntryHash())
	}
}
