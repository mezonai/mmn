package store

// Declare database key prefix for objects
const (
	PrefixAccount = "account:"

	PrefixBlockMeta                 = "blk_meta:"
	PrefixBlock                     = "blk:"
	PrefixBlockFinalized            = "blk_finalized:"
	BlockMetaKeyLatestFinalized     = "latest_finalized"
	BlockMetaKeyLatestFinalizedHash = "latest_finalized_hash"
	BlockMetaKeyLatestStore         = "latest_store"

	PrefixTx     = "tx:"
	PrefixTxMeta = "tx_meta:"

	PrefixLatestVersionContent = "latest_version_content:"
)
