package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"testing"

	"github.com/holiman/uint256"
	"github.com/mezonai/mmn/block"
	"github.com/mezonai/mmn/common"
	"github.com/mezonai/mmn/db"
	"github.com/mezonai/mmn/jsonx"
	"github.com/mezonai/mmn/ledger"
	"github.com/mezonai/mmn/monitoring"
	"github.com/mezonai/mmn/poh"
	"github.com/mezonai/mmn/store"
	"github.com/mezonai/mmn/transaction"
)

var initP2PMetricsOnce sync.Once

func makeSignedTxBlock(t *testing.T, slot uint64, prevHash [32]byte, leaderPub string, leaderPriv ed25519.PrivateKey) *block.BroadcastedBlock {
	t.Helper()

	senderPub, senderPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(sender) failed: %v", err)
	}
	senderAddr := common.EncodeBytesToBase58(senderPub)

	tx := &transaction.Transaction{
		Type:      transaction.TxTypeTransferByKey,
		Sender:    senderAddr,
		Recipient: senderAddr,
		Amount:    uint256.NewInt(0),
		Timestamp: 1700000000000 + slot,
		Nonce:     slot,
	}
	sig := ed25519.Sign(senderPriv, tx.Serialize())
	tx.Signature = common.EncodeBytesToBase58(sig)

	mixin := poh.HashTransactions([]*transaction.Transaction{tx})
	txHash := sha256.Sum256(append(prevHash[:], mixin[:]...))
	tickHash := sha256.Sum256(txHash[:])

	entries := []poh.Entry{
		poh.NewTxEntry(1, txHash, []*transaction.Transaction{tx}),
		poh.NewTickEntry(1, tickHash),
	}
	blk := block.AssembleBlock(slot, prevHash, leaderPub, entries)
	blk.Sign(leaderPriv)
	return blk
}

func TestAddBlockToOrderingQueue_SparseSlotsProceedWithoutStalling(t *testing.T) {
	initP2PMetricsOnce.Do(func() {
		monitoring.InitMetrics()
	})

	provider, err := db.NewLevelDBProvider(t.TempDir())
	if err != nil {
		t.Fatalf("NewLevelDBProvider failed: %v", err)
	}
	defer func() { _ = provider.Close() }()

	accStore, _ := store.NewGenericAccountStore(provider)
	txStore, _ := store.NewGenericTxStore(provider)
	txMetaStore, _ := store.NewGenericTxMetaStore(provider)
	bs, err := store.NewGenericBlockStore(provider, txStore, txMetaStore, accStore, nil)
	if err != nil {
		t.Fatalf("NewGenericBlockStore failed: %v", err)
	}
	ld := ledger.NewLedger(bs, txStore, txMetaStore, accStore, nil, nil)

	leaderPub, leaderPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(leader) failed: %v", err)
	}
	leaderID := common.EncodeBytesToBase58(leaderPub)

	ln := &Libp2pNetwork{
		blockStore:         bs,
		txStore:            txStore,
		blockOrderingQueue: make(map[uint64]*block.BroadcastedBlock),
		nextExpectedSlot:   1,
		worldLatestSlot:    20,
		isListener:         true,
	}

	// Arrive out-of-range-free sparse non-empty blocks at slots 5 and 12 (slots 1..4 and 6..11 were empty & omitted).
	b5 := makeSignedTxBlock(t, 5, sha256.Sum256([]byte("prev4")), leaderID, leaderPriv)
	latest, err := ln.AddBlockToOrderingQueue(b5, bs, ld)
	if err != nil {
		t.Fatalf("AddBlockToOrderingQueue(5) failed: %v", err)
	}
	if latest == nil || latest.Slot != 5 {
		t.Fatalf("expected latest processed slot 5, got %v", latest)
	}
	if ln.nextExpectedSlot != 6 {
		t.Fatalf("expected nextExpectedSlot=6, got %d", ln.nextExpectedSlot)
	}
	if !bs.HasCompleteBlock(5) {
		t.Fatalf("expected slot 5 persisted in blockstore")
	}
	// Ensure no empty blocks were fabricated for slots 1..4
	for slot := uint64(1); slot <= 4; slot++ {
		if bs.HasCompleteBlock(slot) {
			t.Fatalf("unexpected fabricated empty block at slot %d", slot)
		}
	}

	b12 := makeSignedTxBlock(t, 12, sha256.Sum256([]byte("prev11")), leaderID, leaderPriv)
	latest, err = ln.AddBlockToOrderingQueue(b12, bs, ld)
	if err != nil {
		t.Fatalf("AddBlockToOrderingQueue(12) failed: %v", err)
	}
	if latest == nil || latest.Slot != 12 {
		t.Fatalf("expected latest processed slot 12, got %v", latest)
	}
	if ln.nextExpectedSlot != 13 || !bs.HasCompleteBlock(12) {
		t.Fatalf("expected nextExpectedSlot=13 and slot 12 persisted, got next=%d has12=%v", ln.nextExpectedSlot, bs.HasCompleteBlock(12))
	}
	for slot := uint64(6); slot <= 11; slot++ {
		if bs.HasCompleteBlock(slot) {
			t.Fatalf("unexpected fabricated empty block at slot %d", slot)
		}
	}
}

func TestAddBlockToOrderingQueue_InvalidBlockDoesNotAdvanceNextExpectedSlot(t *testing.T) {
	initP2PMetricsOnce.Do(func() {
		monitoring.InitMetrics()
	})

	provider, err := db.NewLevelDBProvider(t.TempDir())
	if err != nil {
		t.Fatalf("NewLevelDBProvider failed: %v", err)
	}
	defer func() { _ = provider.Close() }()

	accStore, _ := store.NewGenericAccountStore(provider)
	txStore, _ := store.NewGenericTxStore(provider)
	txMetaStore, _ := store.NewGenericTxMetaStore(provider)
	bs, err := store.NewGenericBlockStore(provider, txStore, txMetaStore, accStore, nil)
	if err != nil {
		t.Fatalf("NewGenericBlockStore failed: %v", err)
	}
	ld := ledger.NewLedger(bs, txStore, txMetaStore, accStore, nil, nil)

	leaderPub, leaderPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(leader) failed: %v", err)
	}
	leaderID := common.EncodeBytesToBase58(leaderPub)

	ln := &Libp2pNetwork{
		blockStore:         bs,
		txStore:            txStore,
		blockOrderingQueue: make(map[uint64]*block.BroadcastedBlock),
		nextExpectedSlot:   1,
		worldLatestSlot:    20,
		isListener:         true,
	}

	// Send a block at slot 5 with a corrupted signature.
	bad5 := makeSignedTxBlock(t, 5, sha256.Sum256([]byte("prev4")), leaderID, leaderPriv)
	bad5.Signature = []byte("invalid-signature")

	latest, err := ln.AddBlockToOrderingQueue(bad5, bs, ld)
	if err != nil {
		t.Fatalf("AddBlockToOrderingQueue(bad5) failed: %v", err)
	}
	if latest != nil {
		t.Fatalf("expected nil latest processed for invalid block, got slot %d", latest.Slot)
	}
	if ln.nextExpectedSlot != 1 {
		t.Fatalf("expected nextExpectedSlot to remain 1 after failed block, got %d", ln.nextExpectedSlot)
	}
	if bs.HasCompleteBlock(5) {
		t.Fatalf("invalid block at slot 5 must not be stored")
	}

	// Resend a valid block at slot 5; it must still be accepted and advance nextExpectedSlot to 6.
	valid5 := makeSignedTxBlock(t, 5, sha256.Sum256([]byte("prev4")), leaderID, leaderPriv)
	latest, err = ln.AddBlockToOrderingQueue(valid5, bs, ld)
	if err != nil {
		t.Fatalf("AddBlockToOrderingQueue(valid5) failed: %v", err)
	}
	if latest == nil || latest.Slot != 5 {
		t.Fatalf("expected latest processed slot 5, got %v", latest)
	}
	if ln.nextExpectedSlot != 6 {
		t.Fatalf("expected nextExpectedSlot=6 after valid block, got %d", ln.nextExpectedSlot)
	}
	if !bs.HasCompleteBlock(5) {
		t.Fatalf("expected valid slot 5 to be persisted in blockstore")
	}
}

func TestSyncStreamEOF_OnlyFastForwardsWithValidFooter(t *testing.T) {
	initP2PMetricsOnce.Do(func() {
		monitoring.InitMetrics()
	})

	newNet := func(t *testing.T, worldLatest uint64) (*Libp2pNetwork, store.BlockStore, *uint64, *[32]byte) {
		t.Helper()
		provider, err := db.NewLevelDBProvider(t.TempDir())
		if err != nil {
			t.Fatalf("NewLevelDBProvider failed: %v", err)
		}
		t.Cleanup(func() { _ = provider.Close() })

		accStore, _ := store.NewGenericAccountStore(provider)
		txStore, _ := store.NewGenericTxStore(provider)
		txMetaStore, _ := store.NewGenericTxMetaStore(provider)
		bs, err := store.NewGenericBlockStore(provider, txStore, txMetaStore, accStore, nil)
		if err != nil {
			t.Fatalf("NewGenericBlockStore failed: %v", err)
		}

		var resetSlot uint64
		var resetHash [32]byte
		ln := &Libp2pNetwork{
			ctx:                context.Background(),
			blockStore:         bs,
			txStore:            txStore,
			blockOrderingQueue: make(map[uint64]*block.BroadcastedBlock),
			worldLatestSlot:    worldLatest,
			OnForceResetPOH: func(seedHash [32]byte, slot uint64) {
				resetHash = seedHash
				resetSlot = slot
			},
		}
		return ln, bs, &resetSlot, &resetHash
	}

	t.Run("footer behind worldLatest advances only to footer slot and does not mark ready", func(t *testing.T) {
		ln, bs, resetSlot, _ := newNet(t, 15)
		hash10 := sha256.Sum256([]byte("poh-10"))

		var buf bytes.Buffer
		enc := jsonx.NewEncoder(&buf)
		if err := enc.Encode(SyncStreamFooter{SyncedToSlot: 10, SyncedToHash: hash10}); err != nil {
			t.Fatalf("encode footer: %v", err)
		}

		_, _, _, reachedEOF, footer := ln.readSyncStreamFrames(json.NewDecoder(&buf))
		ln.handleSyncStreamEOF(reachedEOF, footer)

		if bs.GetLatestFinalizedSlot() != 10 {
			t.Fatalf("expected latestFinalized=10, got %d", bs.GetLatestFinalizedSlot())
		}
		if boundary, ok := bs.LastEntryInfoAtSlot(10); !ok || boundary.Hash != hash10 {
			t.Fatalf("expected persisted tip hash %x at slot 10, got ok=%v hash=%x", hash10, ok, boundary.Hash)
		}
		if ln.IsNodeReady() {
			t.Fatalf("node must NOT be marked ready while still behind worldLatestSlot (10 < 15)")
		}
		if *resetSlot != 0 {
			t.Fatalf("expected PoH not to be reset yet, got slot %d", *resetSlot)
		}
	})

	t.Run("footer caught up to worldLatest advances resets PoH and marks ready", func(t *testing.T) {
		ln, bs, resetSlot, resetHash := newNet(t, 15)
		hash15 := sha256.Sum256([]byte("poh-15"))

		var buf bytes.Buffer
		enc := jsonx.NewEncoder(&buf)
		if err := enc.Encode(SyncStreamFooter{SyncedToSlot: 15, SyncedToHash: hash15}); err != nil {
			t.Fatalf("encode footer: %v", err)
		}

		_, _, _, reachedEOF, footer := ln.readSyncStreamFrames(json.NewDecoder(&buf))
		ln.handleSyncStreamEOF(reachedEOF, footer)

		if bs.GetLatestFinalizedSlot() != 15 {
			t.Fatalf("expected latestFinalized=15, got %d", bs.GetLatestFinalizedSlot())
		}
		if !ln.IsNodeReady() {
			t.Fatalf("expected node to be marked ready once synced to worldLatestSlot")
		}
		if *resetSlot != 15 || *resetHash != hash15 {
			t.Fatalf("expected PoH reset to (slot=15, hash=%x), got (slot=%d, hash=%x)", hash15, *resetSlot, *resetHash)
		}
	})

	t.Run("early EOF without footer does not advance or mark ready", func(t *testing.T) {
		ln, bs, resetSlot, _ := newNet(t, 15)

		var buf bytes.Buffer
		_, _, _, reachedEOF, footer := ln.readSyncStreamFrames(json.NewDecoder(&buf))
		ln.handleSyncStreamEOF(reachedEOF, footer)

		if bs.GetLatestFinalizedSlot() != 0 {
			t.Fatalf("expected latestFinalized=0 on EOF without footer, got %d", bs.GetLatestFinalizedSlot())
		}
		if ln.IsNodeReady() {
			t.Fatalf("node must NOT be marked ready on EOF without footer")
		}
		if *resetSlot != 0 {
			t.Fatalf("expected PoH not to be reset, got slot %d", *resetSlot)
		}
	})

	t.Run("footer with zero PoH hash does not advance or mark ready", func(t *testing.T) {
		ln, bs, resetSlot, _ := newNet(t, 15)

		var buf bytes.Buffer
		enc := jsonx.NewEncoder(&buf)
		if err := enc.Encode(SyncStreamFooter{SyncedToSlot: 15, SyncedToHash: [32]byte{}}); err != nil {
			t.Fatalf("encode footer: %v", err)
		}

		_, _, _, reachedEOF, footer := ln.readSyncStreamFrames(json.NewDecoder(&buf))
		ln.handleSyncStreamEOF(reachedEOF, footer)

		if bs.GetLatestFinalizedSlot() != 0 {
			t.Fatalf("expected latestFinalized=0 when footer hash is zero, got %d", bs.GetLatestFinalizedSlot())
		}
		if ln.IsNodeReady() {
			t.Fatalf("node must NOT be marked ready when footer hash is zero")
		}
		if *resetSlot != 0 {
			t.Fatalf("expected PoH not to be reset, got slot %d", *resetSlot)
		}
	})

	t.Run("batch followed by footer decodes both frames cleanly", func(t *testing.T) {
		ln, bs, resetSlot, resetHash := newNet(t, 15)
		leaderPub, leaderPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("GenerateKey(leader) failed: %v", err)
		}
		leaderID := common.EncodeBytesToBase58(leaderPub)

		var receivedSlots []uint64
		ln.onSyncResponseReceived = func(blk *block.BroadcastedBlock) error {
			receivedSlots = append(receivedSlots, blk.Slot)
			return nil
		}

		blk5 := makeSignedTxBlock(t, 5, sha256.Sum256([]byte("prev4")), leaderID, leaderPriv)
		batchBytes, err := jsonx.Marshal([]*block.BroadcastedBlock{blk5})
		if err != nil {
			t.Fatalf("marshal batch: %v", err)
		}
		hash15 := sha256.Sum256([]byte("poh-15-batch"))

		var buf bytes.Buffer
		// Write SyncRequest (via jsonx.NewEncoder), batch without trailing newline (matching sendBlockBatchStream), then footer via jsonx.NewEncoder.
		enc := jsonx.NewEncoder(&buf)
		if err := enc.Encode(SyncRequest{RequestID: "req-1", FromSlot: 1, ToSlot: 15}); err != nil {
			t.Fatalf("encode sync request: %v", err)
		}
		buf.Write(batchBytes)
		if err := enc.Encode(SyncStreamFooter{SyncedToSlot: 15, SyncedToHash: hash15}); err != nil {
			t.Fatalf("encode footer: %v", err)
		}

		dec := json.NewDecoder(&buf)
		var decodedReq SyncRequest
		if err := dec.Decode(&decodedReq); err != nil {
			t.Fatalf("decode sync request: %v", err)
		}
		if decodedReq.RequestID != "req-1" || decodedReq.FromSlot != 1 || decodedReq.ToSlot != 15 {
			t.Fatalf("unexpected decoded SyncRequest: %+v", decodedReq)
		}

		_, totalBlocks, processedBlocks, reachedEOF, footer := ln.readSyncStreamFrames(dec)
		ln.handleSyncStreamEOF(reachedEOF, footer)

		if totalBlocks != 1 || processedBlocks != 1 || len(receivedSlots) != 1 || receivedSlots[0] != 5 {
			t.Fatalf("expected 1 block (slot 5) processed, got total=%d processed=%d slots=%v", totalBlocks, processedBlocks, receivedSlots)
		}
		if bs.GetLatestFinalizedSlot() != 15 || !ln.IsNodeReady() {
			t.Fatalf("expected latestFinalized=15 and ready=true, got slot=%d ready=%v", bs.GetLatestFinalizedSlot(), ln.IsNodeReady())
		}
		if *resetSlot != 15 || *resetHash != hash15 {
			t.Fatalf("expected PoH reset to (slot=15, hash=%x), got (slot=%d, hash=%x)", hash15, *resetSlot, *resetHash)
		}
	})
}
