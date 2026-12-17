package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mezonai/mmn/db"
	"github.com/mezonai/mmn/store"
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
