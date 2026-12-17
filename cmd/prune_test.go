package cmd

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"
	"github.com/mezonai/mmn/block"
	"github.com/mezonai/mmn/db"
	"github.com/mezonai/mmn/jsonx"
	"github.com/mezonai/mmn/poh"
	"github.com/mezonai/mmn/store"
	"github.com/mezonai/mmn/transaction"
	"github.com/mezonai/mmn/utils"
)

func TestValidatePruneArgs(t *testing.T) {
	t.Run("rejects unsupported backends", func(t *testing.T) {
		for _, backend := range []string{"", "redis", "postgres", "unknown"} {
			if _, _, err := validatePruneArgs(t.TempDir(), backend, 100); err == nil {
				t.Fatalf("expected error for unsupported backend %q", backend)
			}
		}
	})

	t.Run("rejects non-positive batch size", func(t *testing.T) {
		for _, bs := range []int{0, -10} {
			if _, _, err := validatePruneArgs(t.TempDir(), "leveldb", bs); err == nil {
				t.Fatalf("expected error for batch-size %d", bs)
			}
		}
	})

	t.Run("rejects missing store directory without creating it", func(t *testing.T) {
		dataDir := t.TempDir()
		storeDir := filepath.Join(dataDir, "store")

		if _, _, err := validatePruneArgs(dataDir, "leveldb", 100); err == nil {
			t.Fatalf("expected error for missing store directory")
		}
		if _, err := os.Stat(storeDir); !os.IsNotExist(err) {
			t.Fatalf("validatePruneArgs must not create missing store directory")
		}
	})

	t.Run("rejects uninitialized store directory missing CURRENT", func(t *testing.T) {
		dataDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dataDir, "store"), 0o755); err != nil {
			t.Fatalf("mkdir store: %v", err)
		}

		if _, _, err := validatePruneArgs(dataDir, "rocksdb", 100); err == nil {
			t.Fatalf("expected error when CURRENT manifest file is missing")
		}
	})

	t.Run("accepts existing initialized leveldb directory", func(t *testing.T) {
		dataDir := t.TempDir()
		storeDir := filepath.Join(dataDir, "store")
		provider, err := db.NewLevelDBProvider(storeDir)
		if err != nil {
			t.Fatalf("NewLevelDBProvider failed: %v", err)
		}
		_ = provider.Close()

		gotDir, gotBackend, err := validatePruneArgs(dataDir, "LevelDB", 500)
		if err != nil {
			t.Fatalf("expected valid args to pass, got error: %v", err)
		}
		if gotDir != storeDir || gotBackend != store.LevelDBStoreType {
			t.Fatalf("unexpected result: dir=%s backend=%s", gotDir, gotBackend)
		}
	})
}

func TestRunPruneEmptyBlocks_EndToEndDryRunAndApply(t *testing.T) {
	dataDir := t.TempDir()
	storeDir := filepath.Join(dataDir, "store")

	provider, err := db.NewLevelDBProvider(storeDir)
	if err != nil {
		t.Fatalf("NewLevelDBProvider failed: %v", err)
	}

	putBlock := func(blk *block.Block) {
		blk.Status = block.BlockFinalized
		val, marshalErr := jsonx.Marshal(blk)
		if marshalErr != nil {
			t.Fatalf("marshal slot %d: %v", blk.Slot, marshalErr)
		}
		key := make([]byte, len(store.PrefixBlock)+8)
		copy(key, store.PrefixBlock)
		binary.BigEndian.PutUint64(key[len(store.PrefixBlock):], blk.Slot)
		if putErr := provider.Put(key, val); putErr != nil {
			t.Fatalf("put slot %d: %v", blk.Slot, putErr)
		}
	}

	h0 := sha256.Sum256([]byte("genesis"))
	g0 := utils.BroadcastedBlockToBlock(block.AssembleBlock(0, [32]byte{}, "leader", []poh.Entry{poh.NewTickEntry(1, h0)}))
	h1 := sha256.Sum256(h0[:])
	e1 := utils.BroadcastedBlockToBlock(block.AssembleBlock(1, h0, "leader", []poh.Entry{poh.NewTickEntry(1, h1)}))

	tx := &transaction.Transaction{
		Type:      transaction.TxTypeTransferByKey,
		Sender:    "alice",
		Recipient: "bob",
		Amount:    uint256.NewInt(10),
		Timestamp: 1700000000002,
		Nonce:     1,
	}
	h2Tx := sha256.Sum256(h1[:])
	h2Tick := sha256.Sum256(h2Tx[:])
	b2 := utils.BroadcastedBlockToBlock(block.AssembleBlock(2, h1, "leader", []poh.Entry{
		poh.NewTxEntry(1, h2Tx, []*transaction.Transaction{tx}),
		poh.NewTickEntry(1, h2Tick),
	}))

	h3 := sha256.Sum256(h2Tick[:])
	e3 := utils.BroadcastedBlockToBlock(block.AssembleBlock(3, h2Tick, "leader", []poh.Entry{poh.NewTickEntry(1, h3)}))

	putBlock(g0)
	putBlock(e1)
	putBlock(b2)
	putBlock(e3)

	latestVal := make([]byte, 8)
	binary.BigEndian.PutUint64(latestVal, 3)
	if err = provider.Put([]byte(store.PrefixBlockMeta+store.BlockMetaKeyLatestFinalized), latestVal); err != nil {
		t.Fatalf("put latest_finalized: %v", err)
	}
	_ = provider.Close()

	// Save & restore package-level CLI flags.
	origDir, origDB, origDry, origBatch, origCompact := pruneDataDir, pruneDatabase, pruneDryRun, pruneBatchSize, pruneCompact
	defer func() {
		pruneDataDir, pruneDatabase, pruneDryRun, pruneBatchSize, pruneCompact = origDir, origDB, origDry, origBatch, origCompact
	}()

	pruneDataDir = dataDir
	pruneDatabase = "leveldb"
	pruneBatchSize = 10
	pruneCompact = true

	// 1. Dry-run must not modify DB.
	pruneDryRun = true
	if err = runPruneEmptyBlocks(nil); err != nil {
		t.Fatalf("runPruneEmptyBlocks(dry-run) failed: %v", err)
	}

	pCheck, err := db.NewLevelDBProvider(storeDir)
	if err != nil {
		t.Fatalf("reopen after dry-run: %v", err)
	}
	slot1Key := make([]byte, len(store.PrefixBlock)+8)
	copy(slot1Key, store.PrefixBlock)
	binary.BigEndian.PutUint64(slot1Key[len(store.PrefixBlock):], 1)
	if exists, _ := pCheck.Has(slot1Key); !exists {
		t.Fatalf("dry-run must not delete slot 1")
	}
	_ = pCheck.Close()

	// 2. Apply prune must delete empty slots 1 & 3, preserve 0 & 2, and save latest_finalized_hash.
	pruneDryRun = false
	if err = runPruneEmptyBlocks(nil); err != nil {
		t.Fatalf("runPruneEmptyBlocks(apply) failed: %v", err)
	}

	pAfter, err := db.NewLevelDBProvider(storeDir)
	if err != nil {
		t.Fatalf("reopen after apply: %v", err)
	}
	defer func() { _ = pAfter.Close() }()

	slotKey := func(s uint64) []byte {
		k := make([]byte, len(store.PrefixBlock)+8)
		copy(k, store.PrefixBlock)
		binary.BigEndian.PutUint64(k[len(store.PrefixBlock):], s)
		return k
	}

	if exists, _ := pAfter.Has(slotKey(0)); !exists {
		t.Fatalf("expected genesis slot 0 preserved")
	}
	if exists, _ := pAfter.Has(slotKey(2)); !exists {
		t.Fatalf("expected non-empty slot 2 preserved")
	}
	for _, pruned := range []uint64{1, 3} {
		if exists, _ := pAfter.Has(slotKey(pruned)); exists {
			t.Fatalf("expected empty slot %d deleted", pruned)
		}
	}
	hashBytes, err := pAfter.Get([]byte(store.PrefixBlockMeta + store.BlockMetaKeyLatestFinalizedHash))
	if err != nil || len(hashBytes) != 32 {
		t.Fatalf("expected latest_finalized_hash persisted, got len=%d err=%v", len(hashBytes), err)
	}
	var gotHash [32]byte
	copy(gotHash[:], hashBytes)
	if gotHash != e3.LastEntryHash() {
		t.Fatalf("latest_finalized_hash mismatch: got %x want %x", gotHash, e3.LastEntryHash())
	}
}
