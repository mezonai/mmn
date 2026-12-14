package p2p

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"sync"
	"testing"

	"github.com/holiman/uint256"
	"github.com/mezonai/mmn/block"
	"github.com/mezonai/mmn/common"
	"github.com/mezonai/mmn/db"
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
