package cmd

import (
	"fmt"
	"path/filepath"

	"github.com/mezonai/mmn/store"
	"github.com/spf13/cobra"
)

var (
	pruneDataDir   string
	pruneDatabase  string
	pruneDryRun    bool
	pruneBatchSize int
)

var pruneEmptyBlocksCmd = &cobra.Command{
	Use:   "prune-empty-blocks",
	Short: "Prune historical empty non-genesis blocks from the node database",
	Long: `Scan the node blockstore offline and delete empty non-genesis blocks (slot > 0 with zero transactions)
and their finalized markers while preserving genesis (slot 0), non-empty blocks, and latest_finalized_hash for PoH continuity.
Stop the node before running this command.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runPruneEmptyBlocks()
	},
}

func init() {
	rootCmd.AddCommand(pruneEmptyBlocksCmd)

	pruneEmptyBlocksCmd.Flags().StringVar(&pruneDataDir, "data-dir", ".", "Node data directory containing the store subdirectory")
	pruneEmptyBlocksCmd.Flags().StringVar(&pruneDatabase, "database", "leveldb", "Database backend (leveldb or rocksdb)")
	pruneEmptyBlocksCmd.Flags().BoolVar(&pruneDryRun, "dry-run", false, "Scan and report empty blocks without deleting anything")
	pruneEmptyBlocksCmd.Flags().IntVar(&pruneBatchSize, "batch-size", store.DefaultPruneBatchSize, "Number of empty blocks to delete per database batch")
}

func runPruneEmptyBlocks() error {
	dbStoreDir := filepath.Join(pruneDataDir, "store")
	cfg := &store.StoreConfig{
		Type:      store.StoreType(pruneDatabase),
		Directory: dbStoreDir,
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid store config: %w", err)
	}

	factory := store.NewStoreFactory()
	provider, err := factory.CreateProvider(cfg)
	if err != nil {
		return fmt.Errorf("failed to open database at %s: %w", dbStoreDir, err)
	}
	defer func() {
		_ = provider.Close()
	}()

	stats, err := store.PruneEmptyBlocks(provider, store.PruneOptions{
		DryRun:    pruneDryRun,
		BatchSize: pruneBatchSize,
	})
	if err != nil {
		return err
	}

	modeLabel := "APPLIED"
	if pruneDryRun {
		modeLabel = "DRY-RUN"
	}
	fmt.Printf("[%s] Prune empty blocks completed for %s (%s)\n", modeLabel, dbStoreDir, pruneDatabase)
	fmt.Printf("  Scanned blocks:       %d\n", stats.Scanned)
	fmt.Printf("  Pruned empty blocks:  %d\n", stats.Pruned)
	fmt.Printf("  Kept blocks:          %d\n", stats.Kept)
	fmt.Printf("  Saved latest PoH hash: %v\n", stats.SavedLatestHash)
	return nil
}
