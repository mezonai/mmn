package p2p

import (
	"fmt"
	"sort"

	"github.com/mezonai/mmn/block"
	"github.com/mezonai/mmn/ledger"
	"github.com/mezonai/mmn/logx"
	"github.com/mezonai/mmn/monitoring"
	"github.com/mezonai/mmn/store"
	"github.com/mezonai/mmn/utils"
)

func (ln *Libp2pNetwork) AddBlockToOrderingQueue(blk *block.BroadcastedBlock, bs store.BlockStore, ld *ledger.Ledger) (*block.BroadcastedBlock, error) {
	if blk == nil {
		return nil, fmt.Errorf("block is nil")
	}

	ln.blockOrderingMu.Lock()
	defer ln.blockOrderingMu.Unlock()

	// Skip if block already exists in store
	if existingBlock := bs.HasCompleteBlock(blk.Slot); existingBlock {
		return nil, nil
	}

	// Add block to queue
	ln.blockOrderingQueue[blk.Slot] = blk

	rs := ln.processConsecutiveBlocks(bs, ld)
	return rs, nil
}

// processConsecutiveBlocks processes queued sync blocks in ascending slot order.
// Empty slots are not persisted by peers, so gaps between non-empty slots are expected
// and skipped without stalling or fabricating empty blocks.
func (ln *Libp2pNetwork) processConsecutiveBlocks(bs store.BlockStore, ld *ledger.Ledger) *block.BroadcastedBlock {
	if len(ln.blockOrderingQueue) == 0 {
		return nil
	}

	slots := make([]uint64, 0, len(ln.blockOrderingQueue))
	for slot := range ln.blockOrderingQueue {
		slots = append(slots, slot)
	}
	sort.Slice(slots, func(i, j int) bool {
		return slots[i] < slots[j]
	})

	var processedBlocks []*block.BroadcastedBlock
	for _, slot := range slots {
		if slot < ln.nextExpectedSlot {
			delete(ln.blockOrderingQueue, slot)
			continue
		}
		if ln.worldLatestSlot > 0 && slot > ln.worldLatestSlot {
			break
		}

		blk := ln.blockOrderingQueue[slot]
		delete(ln.blockOrderingQueue, slot)
		processedBlocks = append(processedBlocks, blk)
		ln.nextExpectedSlot = slot + 1
	}

	// Process all collected blocks in ascending slot order
	for _, blk := range processedBlocks {
		if err := ln.processBlock(blk, bs, ld); err != nil {
			logx.Warn("BLOCK:ORDERING", "Failed to process block at slot", err.Error())
			continue
		}
	}

	if len(processedBlocks) > 0 {
		logx.Info("BLOCK:ORDERING", "Processed", len(processedBlocks), "blocks, next expected slot:", ln.nextExpectedSlot)
	}

	if len(processedBlocks) == 0 {
		return nil
	}
	return processedBlocks[len(processedBlocks)-1]
}

func (ln *Libp2pNetwork) processBlock(blk *block.BroadcastedBlock, bs store.BlockStore, ld *ledger.Ledger) error {
	if !blk.VerifySignature() {
		logx.Error("BLOCK", fmt.Sprintf("Invalid signature at slot %d, leaderID: %s", blk.Slot, blk.LeaderID))
		return fmt.Errorf("invalid signature")
	}

	if err := ln.verifyBlockTransactions(blk); err != nil {
		logx.Error("BLOCK", fmt.Sprintf("Transaction verification failed at slot %d: %v", blk.Slot, err))
		return fmt.Errorf("transaction verification failed: %w", err)
	}

	if err := blk.VerifyPoH(); err != nil {
		logx.Error("BLOCK", "Invalid PoH, marking block as InvalidPoH and continuing:", err)
		blk.InvalidPoH = true
		monitoring.IncreaseInvalidPohCount()
	}

	if err := bs.AddBlockPending(blk); err != nil {
		return fmt.Errorf("add pending block error: %w", err)
	}

	if err := ld.FinalizeBlock(utils.BroadcastedBlockToBlock(blk), ln.isListener); err != nil {
		return fmt.Errorf("failed to finalize block at slot %d: %w", blk.Slot, err)
	}

	logx.Info("BLOCK:ORDERING", "Successfully processed block at slot", blk.Slot)
	return nil
}

func (ln *Libp2pNetwork) SetNextExpectedSlot(slot uint64) {
	ln.blockOrderingMu.Lock()
	defer ln.blockOrderingMu.Unlock()

	ln.nextExpectedSlot = slot
	logx.Info("BLOCK:ORDERING", "Set next expected slot to", slot)
}

func (ln *Libp2pNetwork) isLeaderOfSlot(slot uint64) bool {
	if leader, ok := ln.leaderSchedule.LeaderAt(slot); ok && leader == ln.selfPubKey {
		return true
	}
	return false
}
