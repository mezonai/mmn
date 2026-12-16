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

func TestAdvanceLatestFinalized_RejectsZeroHash(t *testing.T) {
	_, bs, _, _, _ := newTestStores(t)

	initialHash := sha256.Sum256([]byte("poh-tip-10"))
	if err := bs.AdvanceLatestFinalized(10, initialHash); err != nil {
		t.Fatalf("AdvanceLatestFinalized(10) failed: %v", err)
	}

	if err := bs.AdvanceLatestFinalized(50, [32]byte{}); err == nil {
		t.Fatalf("expected error when advancing latest finalized to slot > 0 with zero PoH hash")
	}
	if bs.GetLatestFinalizedSlot() != 10 {
		t.Fatalf("expected latestFinalized to remain 10, got %d", bs.GetLatestFinalizedSlot())
	}
	boundary, ok := bs.LastEntryInfoAtSlot(10)
	if !ok || boundary.Hash != initialHash {
		t.Fatalf("expected latest_finalized_hash to remain %x, got ok=%v hash=%x", initialHash, ok, boundary.Hash)
	}
}

func TestLoadLatestFinalized_FallbackFromLegacyDB(t *testing.T) {
	dir := t.TempDir()
	initTestStoreMetrics()

	provider, err := db.NewLevelDBProvider(dir)
	if err != nil {
		t.Fatalf("NewLevelDBProvider failed: %v", err)
	}

	// Seed a legacy DB with persisted block at slot 5 and latest_finalized=5,
	// but WITHOUT latest_finalized_hash metadata.
	b5 := utils.BroadcastedBlockToBlock(makeTickBlock(5, sha256.Sum256([]byte("prev4"))))
	b5.Status = block.BlockFinalized
	val, err := jsonx.Marshal(b5)
	if err != nil {
		t.Fatalf("marshal block 5: %v", err)
	}
	if err := provider.Put(slotToBlockKey(5), val); err != nil {
		t.Fatalf("put block 5: %v", err)
	}
	latestBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(latestBytes, 5)
	if err := provider.Put([]byte(PrefixBlockMeta+BlockMetaKeyLatestFinalized), latestBytes); err != nil {
		t.Fatalf("put latest_finalized: %v", err)
	}
	_ = provider.Close()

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
		t.Fatalf("NewGenericBlockStore failed: %v", err)
	}

	if bs.GetLatestFinalizedSlot() != 5 {
		t.Fatalf("expected latestFinalized=5, got %d", bs.GetLatestFinalizedSlot())
	}
	boundary, ok := bs.LastEntryInfoAtSlot(5)
	if !ok {
		t.Fatalf("expected LastEntryInfoAtSlot(5) to succeed from legacy block fallback")
	}
	if boundary.Hash != b5.LastEntryHash() {
		t.Fatalf("fallback PoH hash mismatch: got %x, want %x", boundary.Hash, b5.LastEntryHash())
	}
}

func TestLoadLatestFinalized_ClampsStaleLatestStore(t *testing.T) {
	dir := t.TempDir()
	initTestStoreMetrics()

	provider, err := db.NewLevelDBProvider(dir)
	if err != nil {
		t.Fatalf("NewLevelDBProvider failed: %v", err)
	}

	// Persist latest_finalized=2 + latest_finalized_hash, and stale latest_store=3
	// where blk:3 does NOT exist in DB.
	tipHash := sha256.Sum256([]byte("tip-slot-2"))
	finalBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(finalBytes, 2)
	if err := provider.Put([]byte(PrefixBlockMeta+BlockMetaKeyLatestFinalized), finalBytes); err != nil {
		t.Fatalf("put latest_finalized: %v", err)
	}
	if err := provider.Put([]byte(PrefixBlockMeta+BlockMetaKeyLatestFinalizedHash), tipHash[:]); err != nil {
		t.Fatalf("put latest_finalized_hash: %v", err)
	}
	storeBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(storeBytes, 3)
	if err := provider.Put([]byte(PrefixBlockMeta+BlockMetaKeyLatestStore), storeBytes); err != nil {
		t.Fatalf("put latest_store: %v", err)
	}
	_ = provider.Close()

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
		t.Fatalf("NewGenericBlockStore failed: %v", err)
	}

	if bs.GetLatestStoreSlot() != 2 {
		t.Fatalf("expected stale latestStore=3 to be clamped to latestFinalized=2, got %d", bs.GetLatestStoreSlot())
	}
	boundary, ok := bs.LastEntryInfoAtSlot(bs.GetLatestStoreSlot())
	if !ok || boundary.Hash != tipHash {
		t.Fatalf("expected LastEntryInfoAtSlot(2) to return tipHash %x, got ok=%v hash=%x", tipHash, ok, boundary.Hash)
	}
}
