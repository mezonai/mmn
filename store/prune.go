package store

import (
	"context"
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
	Context          context.Context
	DryRun           bool
	BatchSize        int
	Compact          bool
	ForceCompact     bool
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

// pruneBlockProjection decodes only the fields needed to validate slot ownership and
// detect transactions, avoiding decoding full PoH hash arrays for millions of empty blocks.
type pruneBlockProjection struct {
	Slot    uint64 `json:"Slot"`
	Entries []struct {
		TxHashes []string `json:"tx_hashes"`
	} `json:"Entries"`
}

func (b *pruneBlockProjection) isEmpty() bool {
	for i := range b.Entries {
		if len(b.Entries[i].TxHashes) > 0 {
			return false
		}
	}
	return true
}

// PruneEmptyBlocks scans persisted blocks in provider offline and removes finalized empty
// non-genesis blocks (0 < slot <= latest_finalized with zero transactions) along with their
// finalized marker keys.
//
// Invariants preserved:
//   - Genesis (slot 0) is always kept.
//   - Non-empty blocks (!blk.IsEmpty()) are always kept.
//   - Unfinalized blocks (slot > latest_finalized) are always kept.
//   - Unparseable, schema-invalid (e.g. {}, null), or slot-mismatched entries are kept rather
//     than silently deleted.
//   - blk_meta:latest_finalized_hash is verified/refreshed against blk:<latest_finalized>
//     BEFORE any deletion so PoH continuity on restart is preserved even if the tip is empty.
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

	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}

	latestFinalized, hasLatestFinalized, err := readLatestFinalizedSlot(provider)
	if err != nil {
		return stats, err
	}

	// Verify or persist latest_finalized_hash BEFORE deleting any empty block at the tip.
	if hasLatestFinalized {
		var saved bool
		saved, err = ensureLatestFinalizedHash(provider, latestFinalized, opts.DryRun)
		if err != nil {
			return stats, err
		}
		stats.SavedLatestHash = saved
	}

	runner := &pruneRunner{
		ctx:                ctx,
		provider:           provider,
		opts:               opts,
		batchSize:          batchSize,
		prefix:             []byte(PrefixBlock),
		latestFinalized:    latestFinalized,
		hasLatestFinalized: hasLatestFinalized,
		stats:              stats,
	}

	if runErr := runner.run(iterable); runErr != nil {
		return runner.stats, runErr
	}

	// Ensure blk_meta:latest_store is consistent with latest_finalized and persisted blocks.
	if hasLatestFinalized {
		var clamped bool
		clamped, err = clampStaleLatestStore(provider, latestFinalized, opts.DryRun)
		if err != nil {
			return runner.stats, err
		}
		runner.stats.ClampedStoreSlot = clamped
	}

	// Compact SSTables to reclaim disk space after bulk deletions (or when explicitly forced).
	shouldCompact := !opts.DryRun && opts.Compact && (runner.stats.Pruned > 0 || opts.ForceCompact)
	if shouldCompact {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return runner.stats, ctxErr
		}
		if compactable, okCompact := provider.(db.CompactableProvider); okCompact {
			if compactErr := compactable.Compact(); compactErr != nil {
				return runner.stats, fmt.Errorf("failed to compact database after prune: %w", compactErr)
			}
			runner.stats.Compacted = true
		}
	}

	return runner.stats, nil
}

type pruneRunner struct {
	ctx                context.Context
	provider           db.DatabaseProvider
	opts               PruneOptions
	batchSize          int
	prefix             []byte
	latestFinalized    uint64
	hasLatestFinalized bool

	batch          db.DatabaseBatch
	pendingInBatch int
	runErr         error
	stats          PruneStats
}

func (r *pruneRunner) run(iterable db.IterableProvider) error {
	if !r.opts.DryRun {
		r.batch = r.provider.Batch()
		defer r.batch.Close()
	}

	iterErr := iterable.IteratePrefix(r.prefix, r.handleBlock)
	if r.runErr != nil {
		return r.runErr
	}
	if iterErr != nil {
		return fmt.Errorf("failed to iterate blocks: %w", iterErr)
	}

	if !r.opts.DryRun && r.pendingInBatch > 0 {
		if err := r.flushBatch(r.latestFinalized); err != nil {
			return err
		}
	}

	return nil
}

func (r *pruneRunner) handleBlock(key, value []byte) bool {
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		r.runErr = ctxErr
		return false
	}

	if len(key) != len(r.prefix)+8 {
		return true
	}

	slot := binary.BigEndian.Uint64(key[len(r.prefix):])
	r.stats.Scanned++

	// Always keep genesis block at slot 0.
	if slot == 0 {
		r.stats.Kept++
		r.maybeReportProgress()
		return true
	}

	// Never prune unfinalized / pending blocks above latest_finalized.
	if !r.hasLatestFinalized || slot > r.latestFinalized {
		r.stats.Kept++
		r.stats.KeptUnfinalized++
		r.maybeReportProgress()
		return true
	}

	var proj pruneBlockProjection
	if unmarshalErr := jsonx.Unmarshal(value, &proj); unmarshalErr != nil || proj.Slot != slot {
		// Keep corrupted, unparseable, schema-invalid ({}, null), or slot-mismatched entries.
		r.stats.Kept++
		r.stats.KeptCorrupted++
		r.maybeReportProgress()
		return true
	}

	if !proj.isEmpty() {
		r.stats.Kept++
		r.maybeReportProgress()
		return true
	}

	if r.opts.DryRun {
		r.stats.Pruned++
		r.maybeReportProgress()
		return true
	}

	r.batch.Delete(slotToBlockKey(slot))
	r.batch.Delete(slotToFinalizedKey(slot))
	r.pendingInBatch++

	if r.pendingInBatch >= r.batchSize {
		if flushErr := r.flushBatch(slot); flushErr != nil {
			r.runErr = flushErr
			return false
		}
	}

	r.maybeReportProgress()
	return true
}

func (r *pruneRunner) flushBatch(slot uint64) error {
	if err := r.batch.Write(); err != nil {
		return fmt.Errorf("failed to flush prune batch at slot %d: %w", slot, err)
	}
	r.stats.Pruned += uint64(r.pendingInBatch)
	r.batch.Reset()
	r.pendingInBatch = 0
	return nil
}

func (r *pruneRunner) maybeReportProgress() {
	if r.opts.OnProgress != nil && r.opts.ProgressInterval > 0 && r.stats.Scanned%r.opts.ProgressInterval == 0 {
		r.opts.OnProgress(r.stats)
	}
}

func readLatestFinalizedSlot(provider db.DatabaseProvider) (slot uint64, exists bool, err error) {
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

	var existing [32]byte
	hasValidExisting := false
	if len(existingHash) == 32 {
		copy(existing[:], existingHash)
		if latestSlot == 0 || existing != ([32]byte{}) {
			hasValidExisting = true
		}
	}

	blkVal, err := provider.Get(slotToBlockKey(latestSlot))
	if err != nil {
		return false, fmt.Errorf("failed to read latest finalized block %d: %w", latestSlot, err)
	}
	if blkVal == nil {
		if latestSlot == 0 || hasValidExisting {
			return false, nil
		}
		return false, fmt.Errorf("cannot preserve PoH tip hash: latest_finalized slot %d has neither latest_finalized_hash nor persisted block", latestSlot)
	}

	var blk block.Block
	if err = jsonx.Unmarshal(blkVal, &blk); err != nil {
		return false, fmt.Errorf("failed to unmarshal latest finalized block %d: %w", latestSlot, err)
	}
	if blk.Slot != latestSlot {
		return false, fmt.Errorf("latest finalized block slot mismatch: key=%d payload=%d", latestSlot, blk.Slot)
	}

	lastEntryHash := blk.LastEntryHash()
	if latestSlot > 0 && lastEntryHash == ([32]byte{}) {
		return false, fmt.Errorf("cannot preserve PoH tip hash: latest_finalized block %d has zero last entry hash", latestSlot)
	}

	if hasValidExisting && existing == lastEntryHash {
		return false, nil
	}

	if !dryRun {
		if err = provider.Put(hashKey, lastEntryHash[:]); err != nil {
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
		var exists bool
		exists, err = provider.Has(slotToBlockKey(latestStore))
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
		if err = provider.Put(storeKey, metaValue); err != nil {
			return false, fmt.Errorf("failed to clamp latest_store to %d: %w", latestFinalized, err)
		}
	}
	return true, nil
}
