package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/mezonai/mmn/block"
	"github.com/mezonai/mmn/db"
	"github.com/mezonai/mmn/jsonx"
	"github.com/mezonai/mmn/utils"
)

func seedLegacyBlock(t *testing.T, provider db.DatabaseProvider, b *block.Block, finalized bool) {
	t.Helper()
	if finalized {
		b.Status = block.BlockFinalized
	}
	val, err := jsonx.Marshal(b)
	if err != nil {
		t.Fatalf("marshal block %d: %v", b.Slot, err)
	}
	if err := provider.Put(slotToBlockKey(b.Slot), val); err != nil {
		t.Fatalf("put block %d: %v", b.Slot, err)
	}
	if finalized {
		if err := provider.Put(slotToFinalizedKey(b.Slot), []byte{1}); err != nil {
			t.Fatalf("put finalized %d: %v", b.Slot, err)
		}
	}
}

func putMetaSlot(t *testing.T, provider db.DatabaseProvider, metaKey string, slot uint64) {
	t.Helper()
	buf := make([]byte, 8)
	binary.BigEndian.PutUint64(buf, slot)
	if err := provider.Put([]byte(PrefixBlockMeta+metaKey), buf); err != nil {
		t.Fatalf("put %s=%d: %v", metaKey, slot, err)
	}
}

func TestPruneEmptyBlocks_DryRunApplyCompactAndRestart(t *testing.T) {
	dir := t.TempDir()
	initTestStoreMetrics()

	provider, err := db.NewLevelDBProvider(dir)
	if err != nil {
		t.Fatalf("NewLevelDBProvider failed: %v", err)
	}

	// Legacy DB: slots 0..3 finalized (slots 1 & 3 empty), slot 4 unfinalized pending empty block,
	// latest_finalized=3, latest_finalized_hash NOT persisted yet.
	genesis := utils.BroadcastedBlockToBlock(makeTickBlock(0, [32]byte{}))
	empty1 := utils.BroadcastedBlockToBlock(makeTickBlock(1, genesis.LastEntryHash()))
	txBlk2Raw, _ := makeTxBlock(2, empty1.LastEntryHash())
	txBlk2 := utils.BroadcastedBlockToBlock(txBlk2Raw)
	empty3 := utils.BroadcastedBlockToBlock(makeTickBlock(3, txBlk2.LastEntryHash()))
	pending4 := utils.BroadcastedBlockToBlock(makeTickBlock(4, empty3.LastEntryHash()))

	seedLegacyBlock(t, provider, genesis, true)
	seedLegacyBlock(t, provider, empty1, true)
	seedLegacyBlock(t, provider, txBlk2, true)
	seedLegacyBlock(t, provider, empty3, true)
	seedLegacyBlock(t, provider, pending4, false)
	putMetaSlot(t, provider, BlockMetaKeyLatestFinalized, 3)
	putMetaSlot(t, provider, BlockMetaKeyLatestStore, 4)

	// 1. Dry-run reports counts without modifying DB or compacting.
	dryStats, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: true, BatchSize: 2, Compact: true})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks(dry-run) failed: %v", err)
	}
	if dryStats.Scanned != 5 || dryStats.Pruned != 2 || dryStats.Kept != 3 || dryStats.KeptUnfinalized != 1 || !dryStats.SavedLatestHash || dryStats.Compacted {
		t.Fatalf("unexpected dry-run stats: %+v", dryStats)
	}
	if exists, _ := provider.Has(slotToBlockKey(1)); !exists {
		t.Fatalf("dry-run must not delete slot 1")
	}
	if h, _ := provider.Get([]byte(PrefixBlockMeta + BlockMetaKeyLatestFinalizedHash)); len(h) != 0 {
		t.Fatalf("dry-run must not persist latest_finalized_hash")
	}

	// 2. Apply prune with compaction and progress callback.
	progressCalls := 0
	stats, err := PruneEmptyBlocks(provider, PruneOptions{
		DryRun:           false,
		BatchSize:        1,
		Compact:          true,
		ProgressInterval: 2,
		OnProgress: func(_ PruneStats) {
			progressCalls++
		},
	})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks(apply) failed: %v", err)
	}
	if stats.Scanned != 5 || stats.Pruned != 2 || stats.Kept != 3 || stats.KeptUnfinalized != 1 || !stats.SavedLatestHash || !stats.Compacted {
		t.Fatalf("unexpected apply stats: %+v", stats)
	}
	if progressCalls != 2 {
		t.Fatalf("expected 2 progress callbacks for 5 blocks with interval 2, got %d", progressCalls)
	}

	// Genesis (0), non-empty (2), and pending unfinalized (4) must be kept.
	for _, keptSlot := range []uint64{0, 2, 4} {
		if exists, _ := provider.Has(slotToBlockKey(keptSlot)); !exists {
			t.Fatalf("expected slot %d to be kept", keptSlot)
		}
	}
	// Finalized empty non-genesis slots (1, 3) and their finalized markers must be deleted.
	for _, prunedSlot := range []uint64{1, 3} {
		if exists, _ := provider.Has(slotToBlockKey(prunedSlot)); exists {
			t.Fatalf("expected empty slot %d block key to be deleted", prunedSlot)
		}
		if exists, _ := provider.Has(slotToFinalizedKey(prunedSlot)); exists {
			t.Fatalf("expected empty slot %d finalized key to be deleted", prunedSlot)
		}
	}

	// 3. Second run must be idempotent (0 pruned, no redundant compaction, no re-save of hash).
	stats2, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: false, BatchSize: 10, Compact: true})
	if err != nil {
		t.Fatalf("second PruneEmptyBlocks failed: %v", err)
	}
	if stats2.Pruned != 0 || stats2.SavedLatestHash || stats2.Compacted {
		t.Fatalf("expected idempotent second run, got %+v", stats2)
	}
	_ = provider.Close()

	// 4. Reopen GenericBlockStore after prune and verify PoH tip hash survives restart.
	provider2, err := db.NewLevelDBProvider(dir)
	if err != nil {
		t.Fatalf("reopen LevelDBProvider failed: %v", err)
	}
	defer func() { _ = provider2.Close() }()

	accStore, _ := NewGenericAccountStore(provider2)
	txStore, _ := NewGenericTxStore(provider2)
	txMetaStore, _ := NewGenericTxMetaStore(provider2)
	bs, err := NewGenericBlockStore(provider2, txStore, txMetaStore, accStore, nil)
	if err != nil {
		t.Fatalf("NewGenericBlockStore after prune failed: %v", err)
	}

	if bs.GetLatestFinalizedSlot() != 3 {
		t.Fatalf("expected latestFinalized=3 after restart, got %d", bs.GetLatestFinalizedSlot())
	}
	boundary, ok := bs.LastEntryInfoAtSlot(3)
	if !ok || boundary.Hash != empty3.LastEntryHash() {
		t.Fatalf("expected PoH tip hash %x at slot 3 after restart, got ok=%v hash=%x", empty3.LastEntryHash(), ok, boundary.Hash)
	}
}

func TestPruneEmptyBlocks_ErrorsWhenLatestFinalizedTipMissingWithoutHash(t *testing.T) {
	provider, _, _, _, _ := newTestStores(t)

	// Seed slot 1 empty, latest_finalized=5, but blk:5 and latest_finalized_hash are both missing.
	genesis := utils.BroadcastedBlockToBlock(makeTickBlock(0, [32]byte{}))
	empty1 := utils.BroadcastedBlockToBlock(makeTickBlock(1, genesis.LastEntryHash()))
	seedLegacyBlock(t, provider, genesis, true)
	seedLegacyBlock(t, provider, empty1, true)
	putMetaSlot(t, provider, BlockMetaKeyLatestFinalized, 5)

	if _, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: false}); err == nil {
		t.Fatalf("expected error when latest_finalized > 0 has neither latest_finalized_hash nor persisted tip block")
	}
	// Slot 1 must NOT have been deleted because prune aborted before iteration.
	if exists, _ := provider.Has(slotToBlockKey(1)); !exists {
		t.Fatalf("expected slot 1 to remain untouched after preflight error")
	}
}

func TestPruneEmptyBlocks_ClampsStaleLatestStoreAndKeepsCorruptEntries(t *testing.T) {
	provider, _, _, _, _ := newTestStores(t)

	genesis := utils.BroadcastedBlockToBlock(makeTickBlock(0, [32]byte{}))
	empty1 := utils.BroadcastedBlockToBlock(makeTickBlock(1, genesis.LastEntryHash()))
	seedLegacyBlock(t, provider, genesis, true)
	seedLegacyBlock(t, provider, empty1, true)

	// Corrupt JSON entry at slot 2 must be kept rather than silently deleted.
	if err := provider.Put(slotToBlockKey(2), []byte("{corrupt-json")); err != nil {
		t.Fatalf("put corrupt block 2: %v", err)
	}

	tipHash := sha256.Sum256([]byte("tip-slot-3"))
	putMetaSlot(t, provider, BlockMetaKeyLatestFinalized, 3)
	if err := provider.Put([]byte(PrefixBlockMeta+BlockMetaKeyLatestFinalizedHash), tipHash[:]); err != nil {
		t.Fatalf("put latest_finalized_hash: %v", err)
	}
	// Stale latest_store=9 where blk:9 does NOT exist.
	putMetaSlot(t, provider, BlockMetaKeyLatestStore, 9)

	stats, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: false, BatchSize: 10, Compact: false})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks failed: %v", err)
	}
	if stats.Pruned != 1 || stats.KeptCorrupted != 1 || !stats.ClampedStoreSlot {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if exists, _ := provider.Has(slotToBlockKey(2)); !exists {
		t.Fatalf("corrupted entry at slot 2 must be preserved")
	}

	storeVal, err := provider.Get([]byte(PrefixBlockMeta + BlockMetaKeyLatestStore))
	if err != nil || len(storeVal) != 8 {
		t.Fatalf("failed to read clamped latest_store: len=%d err=%v", len(storeVal), err)
	}
	if got := binary.BigEndian.Uint64(storeVal); got != 3 {
		t.Fatalf("expected latest_store clamped to 3, got %d", got)
	}
}

func TestPruneEmptyBlocks_EmptyDBWithoutLatestFinalized(t *testing.T) {
	provider, _, _, _, _ := newTestStores(t)

	// Unfinalized block exists without latest_finalized metadata.
	pending1 := utils.BroadcastedBlockToBlock(makeTickBlock(1, [32]byte{}))
	seedLegacyBlock(t, provider, pending1, false)

	stats, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: false, Compact: true})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks on empty-meta DB failed: %v", err)
	}
	if stats.Scanned != 1 || stats.Pruned != 0 || stats.Kept != 1 || stats.KeptUnfinalized != 1 || stats.SavedLatestHash || stats.Compacted {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if exists, _ := provider.Has(slotToBlockKey(1)); !exists {
		t.Fatalf("unfinalized slot 1 must be kept when latest_finalized is absent")
	}
}

func TestPruneEmptyBlocks_GenesisOnlyDB(t *testing.T) {
	provider, _, _, _, _ := newTestStores(t)

	genesis := utils.BroadcastedBlockToBlock(makeTickBlock(0, [32]byte{}))
	seedLegacyBlock(t, provider, genesis, true)
	putMetaSlot(t, provider, BlockMetaKeyLatestFinalized, 0)

	stats, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: false, Compact: true})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks on genesis-only DB failed: %v", err)
	}
	if stats.Scanned != 1 || stats.Pruned != 0 || stats.Kept != 1 || !stats.SavedLatestHash || stats.Compacted {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if exists, _ := provider.Has(slotToBlockKey(0)); !exists {
		t.Fatalf("genesis slot 0 must be preserved")
	}
}

func TestPruneEmptyBlocks_ClampsLatestStoreBehindLatestFinalized(t *testing.T) {
	provider, _, _, _, _ := newTestStores(t)

	genesis := utils.BroadcastedBlockToBlock(makeTickBlock(0, [32]byte{}))
	empty1 := utils.BroadcastedBlockToBlock(makeTickBlock(1, genesis.LastEntryHash()))
	empty2 := utils.BroadcastedBlockToBlock(makeTickBlock(2, empty1.LastEntryHash()))
	seedLegacyBlock(t, provider, genesis, true)
	seedLegacyBlock(t, provider, empty1, true)
	seedLegacyBlock(t, provider, empty2, true)
	putMetaSlot(t, provider, BlockMetaKeyLatestFinalized, 2)
	putMetaSlot(t, provider, BlockMetaKeyLatestStore, 1) // latest_store < latest_finalized

	stats, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: false, Compact: false})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks failed: %v", err)
	}
	if stats.Pruned != 2 || !stats.ClampedStoreSlot {
		t.Fatalf("expected 2 pruned and ClampedStoreSlot=true, got %+v", stats)
	}

	storeVal, err := provider.Get([]byte(PrefixBlockMeta + BlockMetaKeyLatestStore))
	if err != nil || len(storeVal) != 8 {
		t.Fatalf("read latest_store failed: len=%d err=%v", len(storeVal), err)
	}
	if got := binary.BigEndian.Uint64(storeVal); got != 2 {
		t.Fatalf("expected latest_store bumped to 2, got %d", got)
	}
}

func TestPruneEmptyBlocks_RefreshesStaleLatestFinalizedHashWhenTipBlockExists(t *testing.T) {
	provider, _, _, _, _ := newTestStores(t)

	genesis := utils.BroadcastedBlockToBlock(makeTickBlock(0, [32]byte{}))
	empty1 := utils.BroadcastedBlockToBlock(makeTickBlock(1, genesis.LastEntryHash()))
	empty2 := utils.BroadcastedBlockToBlock(makeTickBlock(2, empty1.LastEntryHash()))
	seedLegacyBlock(t, provider, genesis, true)
	seedLegacyBlock(t, provider, empty1, true)
	seedLegacyBlock(t, provider, empty2, true)
	putMetaSlot(t, provider, BlockMetaKeyLatestFinalized, 2)

	// Simulate rollback: latest_finalized_hash holds stale hash from slot 1 instead of slot 2.
	staleHash := empty1.LastEntryHash()
	if err := provider.Put([]byte(PrefixBlockMeta+BlockMetaKeyLatestFinalizedHash), staleHash[:]); err != nil {
		t.Fatalf("put stale latest_finalized_hash: %v", err)
	}

	stats, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: false, Compact: false})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks failed: %v", err)
	}
	if !stats.SavedLatestHash || stats.Pruned != 2 {
		t.Fatalf("expected SavedLatestHash=true and Pruned=2, got %+v", stats)
	}

	savedBytes, err := provider.Get([]byte(PrefixBlockMeta + BlockMetaKeyLatestFinalizedHash))
	if err != nil || len(savedBytes) != 32 {
		t.Fatalf("read latest_finalized_hash failed: len=%d err=%v", len(savedBytes), err)
	}
	var gotHash [32]byte
	copy(gotHash[:], savedBytes)
	if gotHash != empty2.LastEntryHash() {
		t.Fatalf("expected latest_finalized_hash refreshed to slot 2 hash %x, got %x", empty2.LastEntryHash(), gotHash)
	}
}

func TestPruneEmptyBlocks_ValidJSONButCorruptOrWrongSlotKeptAsCorrupted(t *testing.T) {
	provider, _, _, _, _ := newTestStores(t)

	genesis := utils.BroadcastedBlockToBlock(makeTickBlock(0, [32]byte{}))
	empty4 := utils.BroadcastedBlockToBlock(makeTickBlock(4, genesis.LastEntryHash()))
	seedLegacyBlock(t, provider, genesis, true)
	seedLegacyBlock(t, provider, empty4, true)

	// Slot 1: valid JSON empty object "{}" (Slot unmarshals to 0 != 1).
	if err := provider.Put(slotToBlockKey(1), []byte("{}")); err != nil {
		t.Fatalf("put slot 1: %v", err)
	}
	// Slot 2: valid JSON "null".
	if err := provider.Put(slotToBlockKey(2), []byte("null")); err != nil {
		t.Fatalf("put slot 2: %v", err)
	}
	// Slot 3: valid block JSON whose payload Slot (99) does not match key slot (3).
	wrongSlotBlk := utils.BroadcastedBlockToBlock(makeTickBlock(99, genesis.LastEntryHash()))
	wrongSlotBytes, err := jsonx.Marshal(wrongSlotBlk)
	if err != nil {
		t.Fatalf("marshal wrongSlotBlk: %v", err)
	}
	if err := provider.Put(slotToBlockKey(3), wrongSlotBytes); err != nil {
		t.Fatalf("put slot 3: %v", err)
	}

	putMetaSlot(t, provider, BlockMetaKeyLatestFinalized, 4)

	stats, err := PruneEmptyBlocks(provider, PruneOptions{DryRun: false, Compact: false})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks failed: %v", err)
	}
	if stats.Pruned != 1 || stats.KeptCorrupted != 3 {
		t.Fatalf("expected Pruned=1 (slot 4) and KeptCorrupted=3 (slots 1,2,3), got %+v", stats)
	}
	for _, slot := range []uint64{1, 2, 3} {
		if exists, _ := provider.Has(slotToBlockKey(slot)); !exists {
			t.Fatalf("corrupted/mismatched slot %d must NOT be deleted", slot)
		}
	}
	if exists, _ := provider.Has(slotToBlockKey(4)); exists {
		t.Fatalf("valid empty slot 4 should be pruned")
	}
}

func TestPruneEmptyBlocks_ForceCompactAndContextCancellation(t *testing.T) {
	provider, _, _, _, _ := newTestStores(t)

	genesis := utils.BroadcastedBlockToBlock(makeTickBlock(0, [32]byte{}))
	seedLegacyBlock(t, provider, genesis, true)
	putMetaSlot(t, provider, BlockMetaKeyLatestFinalized, 0)

	// ForceCompact compacts even when Pruned == 0.
	stats, err := PruneEmptyBlocks(provider, PruneOptions{
		DryRun:       false,
		Compact:      true,
		ForceCompact: true,
	})
	if err != nil {
		t.Fatalf("PruneEmptyBlocks(ForceCompact) failed: %v", err)
	}
	if stats.Pruned != 0 || !stats.Compacted {
		t.Fatalf("expected Pruned=0 and Compacted=true, got %+v", stats)
	}

	// Pre-canceled context stops cleanly with context.Canceled.
	empty1 := utils.BroadcastedBlockToBlock(makeTickBlock(1, genesis.LastEntryHash()))
	seedLegacyBlock(t, provider, empty1, true)
	putMetaSlot(t, provider, BlockMetaKeyLatestFinalized, 1)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = PruneEmptyBlocks(provider, PruneOptions{Context: ctx, DryRun: false})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if exists, _ := provider.Has(slotToBlockKey(1)); !exists {
		t.Fatalf("slot 1 must not be deleted when context is canceled before iteration")
	}
}
