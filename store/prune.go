package store

import (
	"encoding/binary"
	"fmt"

	"github.com/mezonai/mmn/block"
	"github.com/mezonai/mmn/db"
	"github.com/mezonai/mmn/jsonx"
)

const DefaultPruneBatchSize = 1000

// PruneOptions configures offline pruning of empty non-genesis blocks.
type PruneOptions struct {
	DryRun    bool
	BatchSize int
}

// PruneStats summarizes the outcome of PruneEmptyBlocks.
type PruneStats struct {
	Scanned         uint64
	Pruned          uint64
	Kept            uint64
	SavedLatestHash bool
}

// PruneEmptyBlocks scans persisted blocks in provider and removes empty non-genesis blocks
// (slot > 0 with zero transactions) along with their finalized marker keys.
// Before pruning, it ensures blk_meta:latest_finalized_hash is persisted so PoH continuity
// on restart is preserved even if the latest finalized block is empty.
func PruneEmptyBlocks(provider db.DatabaseProvider, opts PruneOptions) (PruneStats, error) {
	var stats PruneStats
	if provider == nil {
		return stats, fmt.Errorf("database provider cannot be nil")
	}

	iterable, ok := provider.(db.IterableProvider)
	if !ok {
		return stats, fmt.Errorf("database provider does not support prefix iteration")
	}

	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultPruneBatchSize
	}

	// Preserve latest_finalized_hash before deleting any empty block at the tip.
	if saved, err := ensureLatestFinalizedHash(provider, opts.DryRun); err != nil {
		return stats, err
	} else {
		stats.SavedLatestHash = saved
	}

	prefix := []byte(PrefixBlock)
	var batch db.DatabaseBatch
	if !opts.DryRun {
		batch = provider.Batch()
		defer batch.Close()
	}

	pendingInBatch := 0
	var writeErr error

	iterErr := iterable.IteratePrefix(prefix, func(key, value []byte) bool {
		if len(key) != len(prefix)+8 {
			return true
		}

		slot := binary.BigEndian.Uint64(key[len(prefix):])
		stats.Scanned++

		// Always keep genesis block at slot 0.
		if slot == 0 {
			stats.Kept++
			return true
		}

		var blk block.Block
		if err := jsonx.Unmarshal(value, &blk); err != nil {
			// Keep corrupted/unparseable entries rather than silently deleting them.
			stats.Kept++
			return true
		}

		if !blk.IsEmpty() {
			stats.Kept++
			return true
		}

		stats.Pruned++
		if !opts.DryRun {
			batch.Delete(slotToBlockKey(slot))
			batch.Delete(slotToFinalizedKey(slot))
			pendingInBatch++

			if pendingInBatch >= batchSize {
				if err := batch.Write(); err != nil {
					writeErr = fmt.Errorf("failed to flush prune batch at slot %d: %w", slot, err)
					return false
				}
				batch.Reset()
				pendingInBatch = 0
			}
		}

		return true
	})

	if writeErr != nil {
		return stats, writeErr
	}
	if iterErr != nil {
		return stats, fmt.Errorf("failed to iterate blocks: %w", iterErr)
	}

	if !opts.DryRun && pendingInBatch > 0 {
		if err := batch.Write(); err != nil {
			return stats, fmt.Errorf("failed to flush final prune batch: %w", err)
		}
	}

	return stats, nil
}

func ensureLatestFinalizedHash(provider db.DatabaseProvider, dryRun bool) (bool, error) {
	hashKey := []byte(PrefixBlockMeta + BlockMetaKeyLatestFinalizedHash)
	existingHash, err := provider.Get(hashKey)
	if err != nil {
		return false, fmt.Errorf("failed to check latest_finalized_hash: %w", err)
	}
	if len(existingHash) == 32 {
		return false, nil
	}

	latestKey := []byte(PrefixBlockMeta + BlockMetaKeyLatestFinalized)
	latestVal, err := provider.Get(latestKey)
	if err != nil {
		return false, fmt.Errorf("failed to read latest_finalized: %w", err)
	}
	if len(latestVal) != 8 {
		return false, nil
	}

	latestSlot := binary.BigEndian.Uint64(latestVal)
	blkVal, err := provider.Get(slotToBlockKey(latestSlot))
	if err != nil {
		return false, fmt.Errorf("failed to read latest finalized block %d: %w", latestSlot, err)
	}
	if blkVal == nil {
		return false, nil
	}

	var blk block.Block
	if err := jsonx.Unmarshal(blkVal, &blk); err != nil {
		return false, fmt.Errorf("failed to unmarshal latest finalized block %d: %w", latestSlot, err)
	}

	lastEntryHash := blk.LastEntryHash()
	if !dryRun {
		if err := provider.Put(hashKey, lastEntryHash[:]); err != nil {
			return false, fmt.Errorf("failed to persist latest_finalized_hash: %w", err)
		}
	}
	return true, nil
}
