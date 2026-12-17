package cmd

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mezonai/mmn/store"
	"github.com/spf13/cobra"
)

var (
	pruneDataDir   string
	pruneDatabase  string
	pruneDryRun    bool
	pruneBatchSize int
	pruneCompact   bool
)

var pruneEmptyBlocksCmd = &cobra.Command{
	Use:   "prune-empty-blocks",
	Short: "Prune historical empty non-genesis blocks from the node database",
	Long: `Scan the node blockstore offline and delete finalized empty non-genesis blocks
(0 < slot <= latest_finalized with zero transactions) and their finalized markers
while preserving genesis (slot 0), non-empty blocks, unfinalized blocks, and
blk_meta:latest_finalized_hash for PoH continuity.

IMPORTANT: Stop the node process before running this command.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runPruneEmptyBlocks()
	},
}

func init() {
	rootCmd.AddCommand(pruneEmptyBlocksCmd)

	pruneEmptyBlocksCmd.Flags().StringVar(&pruneDataDir, "data-dir", ".", "Node data directory containing the store subdirectory")
	pruneEmptyBlocksCmd.Flags().StringVar(&pruneDatabase, "database", "leveldb", "Database backend (leveldb or rocksdb)")
	pruneEmptyBlocksCmd.Flags().BoolVar(&pruneDryRun, "dry-run", false, "Scan and report empty blocks without modifying the database")
	pruneEmptyBlocksCmd.Flags().IntVar(&pruneBatchSize, "batch-size", store.DefaultPruneBatchSize, "Number of empty blocks to delete per database batch")
	pruneEmptyBlocksCmd.Flags().BoolVar(&pruneCompact, "compact", true, "Run full database compaction after pruning to reclaim disk space")
}

func validatePruneArgs(dataDir, database string, batchSize int) (string, store.StoreType, error) {
	backend := store.StoreType(strings.ToLower(strings.TrimSpace(database)))
	switch backend {
	case store.LevelDBStoreType, store.RocksDBStoreType:
	default:
		return "", "", fmt.Errorf("unsupported database backend %q: must be %q or %q", database, store.LevelDBStoreType, store.RocksDBStoreType)
	}

	if batchSize <= 0 {
		return "", "", fmt.Errorf("invalid batch-size %d: must be greater than 0", batchSize)
	}

	dbStoreDir := filepath.Join(dataDir, "store")
	info, err := os.Stat(dbStoreDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", fmt.Errorf("database store directory does not exist: %s (check --data-dir)", dbStoreDir)
		}
		return "", "", fmt.Errorf("failed to inspect database store directory %s: %w", dbStoreDir, err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("database store path is not a directory: %s", dbStoreDir)
	}

	// Both LevelDB and RocksDB maintain a CURRENT manifest pointer inside valid DB directories.
	// Checking for CURRENT prevents accidentally creating a fresh empty DB on an uninitialized directory.
	currentFile := filepath.Join(dbStoreDir, "CURRENT")
	if _, err := os.Stat(currentFile); err != nil {
		if os.IsNotExist(err) {
			return "", "", fmt.Errorf("no existing %s database found at %s (missing CURRENT file)", backend, dbStoreDir)
		}
		return "", "", fmt.Errorf("failed to inspect %s: %w", currentFile, err)
	}

	return dbStoreDir, backend, nil
}

func runPruneEmptyBlocks() error {
	dbStoreDir, backend, err := validatePruneArgs(pruneDataDir, pruneDatabase, pruneBatchSize)
	if err != nil {
		return err
	}

	sizeBefore := dirSizeBytes(dbStoreDir)
	startedAt := time.Now()

	factory := store.NewStoreFactory()
	provider, err := factory.CreateProvider(&store.StoreConfig{
		Type:      backend,
		Directory: dbStoreDir,
	})
	if err != nil {
		return fmt.Errorf("failed to open database at %s: %w", dbStoreDir, err)
	}
	defer func() {
		_ = provider.Close()
	}()

	stats, err := store.PruneEmptyBlocks(provider, store.PruneOptions{
		DryRun:           pruneDryRun,
		BatchSize:        pruneBatchSize,
		Compact:          pruneCompact,
		ProgressInterval: store.DefaultPruneProgressInterval,
		OnProgress: func(p store.PruneStats) {
			fmt.Printf("  progress: scanned=%d pruned=%d kept=%d elapsed=%s\n",
				p.Scanned, p.Pruned, p.Kept, time.Since(startedAt).Round(time.Second))
		},
	})
	if err != nil {
		return err
	}

	// Close DB before measuring final directory size so WAL/manifest files are flushed.
	if err := provider.Close(); err != nil {
		return fmt.Errorf("failed to close database after prune: %w", err)
	}
	sizeAfter := dirSizeBytes(dbStoreDir)

	modeLabel := "APPLIED"
	if pruneDryRun {
		modeLabel = "DRY-RUN"
	}
	fmt.Printf("[%s] Prune empty blocks completed for %s (%s) in %s\n",
		modeLabel, dbStoreDir, backend, time.Since(startedAt).Round(time.Millisecond))
	fmt.Printf("  Scanned blocks:        %d\n", stats.Scanned)
	fmt.Printf("  Pruned empty blocks:   %d\n", stats.Pruned)
	fmt.Printf("  Kept blocks:           %d (unfinalized=%d, corrupted=%d)\n", stats.Kept, stats.KeptUnfinalized, stats.KeptCorrupted)
	fmt.Printf("  Saved latest PoH hash: %v\n", stats.SavedLatestHash)
	fmt.Printf("  Clamped latest_store:  %v\n", stats.ClampedStoreSlot)
	fmt.Printf("  Compacted DB:          %v\n", stats.Compacted)
	fmt.Printf("  Store size:            %s -> %s\n", formatBytes(sizeBefore), formatBytes(sizeAfter))
	return nil
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
