package store

import (
	"encoding/binary"
	"fmt"

	"github.com/mezonai/mmn/block"
	"github.com/mezonai/mmn/db"
	"github.com/mezonai/mmn/jsonx"
)

const (
	DefaultPruneBatchSize        = 1000
	DefaultPruneProgressInterval = 100000
)

// PruneOptions configures offline pruning of empty non-genesis blocks.
type PruneOptions struct {
	DryRun           bool
	BatchSize        int
	Compact          bool
	ProgressInterval uint64
	OnProgress       func(PruneStats)
}

// PruneStats summarizes the outcome of PruneEmptyBlocks.
type PruneStats struct {
	Scanned          uint64
	Pruned           uint64
	Kept             uint64
	KeptUnfinalized  uint64
	KeptCorrupted    uint64
	SavedLatestHash  bool
	ClampedStoreSlot bool
	Compacted        bool
}

// PruneEmptyBlocks scans persisted blocks in provider offline and removes finalized empty
// non-genesis blocks (0 < slot <= latest_finalized with zero transactions) along with their
// finalized marker keys.
//
// Invariants preserved:
//   - Genesis (slot 0) is always kept.
//   - Non-empty blocks (!blk.IsEmpty()) are always kept.
//   - Unfinalized blocks (slot > latest_finalized) are always kept.
//   - Unparseable/corrupt entries are kept rather than silently deleted.
//   - blk_meta:latest_finalized_hash is persisted BEFORE any deletion so PoH continuity on
//     restart is preserved even when the tip slot is empty.
//   - Stale blk_meta:latest_store pointing to a missing block (or behind latest_finalized)
//     is clamped to latest_finalized.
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

	latestFinalized, hasLatestFinalized, err := readLatestFinalizedSlot(provider)
	if err != nil {
		return stats, err
	}

	// Preserve latest_finalized_hash BEFORE deleting any empty block at the tip.
	if hasLatestFinalized {
		saved, err := ensureLatestFinalizedHash(provider, latestFinalized, opts.DryRun)
		if err != nil {
			return stats, err
		}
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

		defer func() {
			if opts.OnProgress != nil && opts.ProgressInterval > 0 && stats.Scanned%opts.ProgressInterval == 0 {
				opts.OnProgress(stats)
			}
		}()

		// Always keep genesis block at slot 0.
		if slot == 0 {
			stats.Kept++
			return true
		}

		// Never prune unfinalized / pending blocks above latest_finalized.
		if !hasLatestFinalized || slot > latestFinalized {
			stats.Kept++
			stats.KeptUnfinalized++
			return true
		}

		var blk block.Block
		if err := jsonx.Unmarshal(value, &blk); err != nil {
			// Keep corrupted/unparseable entries rather than silently deleting them.
			stats.Kept++
			stats.KeptCorrupted++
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

	// Ensure blk_meta:latest_store is consistent with latest_finalized and persisted blocks.
	if hasLatestFinalized {
		clamped, err := clampStaleLatestStore(provider, latestFinalized, opts.DryRun)
		if err != nil {
			return stats, err
		}
		stats.ClampedStoreSlot = clamped
	}

	// Compact SSTables to reclaim disk space after bulk deletions.
	if !opts.DryRun && opts.Compact && stats.Pruned > 0 {
		if compactable, ok := provider.(db.CompactableProvider); ok {
			if err := compactable.Compact(); err != nil {
				return stats, fmt.Errorf("failed to compact database after prune: %w", err)
			}
			stats.Compacted = true
		}
	}

	return stats, nil
}

func readLatestFinalizedSlot(provider db.DatabaseProvider) (uint64, bool, error) {
	latestKey := []byte(PrefixBlockMeta + BlockMetaKeyLatestFinalized)
	latestVal, err := provider.Get(latestKey)
	if err != nil {
		return 0, false, fmt.Errorf("failed to read latest_finalized: %w", err)
	}
	if latestVal == nil {
		return 0, false, nil
	}
	if len(latestVal) != 8 {
		return 0, false, fmt.Errorf("invalid latest_finalized value length: %d", len(latestVal))
	}
	return binary.BigEndian.Uint64(latestVal), true, nil
}

func ensureLatestFinalizedHash(provider db.DatabaseProvider, latestSlot uint64, dryRun bool) (bool, error) {
	hashKey := []byte(PrefixBlockMeta + BlockMetaKeyLatestFinalizedHash)
	existingHash, err := provider.Get(hashKey)
	if err != nil {
		return false, fmt.Errorf("failed to check latest_finalized_hash: %w", err)
	}
	if len(existingHash) == 32 {
		var h [32]byte
		copy(h[:], existingHash)
		if latestSlot == 0 || h != ([32]byte{}) {
			return false, nil
		}
	}

	blkVal, err := provider.Get(slotToBlockKey(latestSlot))
	if err != nil {
		return false, fmt.Errorf("failed to read latest finalized block %d: %w", latestSlot, err)
	}
	if blkVal == nil {
		if latestSlot == 0 {
			return false, nil
		}
		return false, fmt.Errorf("cannot preserve PoH tip hash: latest_finalized slot %d has neither latest_finalized_hash nor persisted block", latestSlot)
	}

	var blk block.Block
	if err := jsonx.Unmarshal(blkVal, &blk); err != nil {
		return false, fmt.Errorf("failed to unmarshal latest finalized block %d: %w", latestSlot, err)
	}

	lastEntryHash := blk.LastEntryHash()
	if latestSlot > 0 && lastEntryHash == ([32]byte{}) {
		return false, fmt.Errorf("cannot preserve PoH tip hash: latest_finalized block %d has zero last entry hash", latestSlot)
	}

	if !dryRun {
		if err := provider.Put(hashKey, lastEntryHash[:]); err != nil {
			return false, fmt.Errorf("failed to persist latest_finalized_hash: %w", err)
		}
	}
	return true, nil
}

func clampStaleLatestStore(provider db.DatabaseProvider, latestFinalized uint64, dryRun bool) (bool, error) {
	storeKey := []byte(PrefixBlockMeta + BlockMetaKeyLatestStore)
	storeVal, err := provider.Get(storeKey)
	if err != nil {
		return false, fmt.Errorf("failed to read latest_store: %w", err)
	}
	if storeVal == nil {
		return false, nil
	}
	if len(storeVal) != 8 {
		return false, fmt.Errorf("invalid latest_store value length: %d", len(storeVal))
	}

	latestStore := binary.BigEndian.Uint64(storeVal)
	needsClamp := latestStore < latestFinalized
	if !needsClamp && latestStore > latestFinalized {
		exists, err := provider.Has(slotToBlockKey(latestStore))
		if err != nil {
			return false, fmt.Errorf("failed to check block for latest_store slot %d: %w", latestStore, err)
		}
		if !exists {
			needsClamp = true
		}
	}
	if !needsClamp {
		return false, nil
	}

	if !dryRun {
		metaValue := make([]byte, 8)
		binary.BigEndian.PutUint64(metaValue, latestFinalized)
		if err := provider.Put(storeKey, metaValue); err != nil {
			return false, fmt.Errorf("failed to clamp latest_store to %d: %w", latestFinalized, err)
		}
	}
	return true, nil
}
