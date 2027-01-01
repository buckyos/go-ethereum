package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/trie"
)

// ErrUSDBHeadDurability stops the miner on an ambiguous write. A restart must
// re-open and validate the database before more local blocks can be published.
var ErrUSDBHeadDurability = errors.New("USDB durable head unavailable")

type usdbHeadRecord struct {
	Version uint64
	Genesis common.Hash
	Number  uint64
	Hash    common.Hash
	Parent  common.Hash
	Root    common.Hash
}

func (bc *BlockChain) headRecord(block *types.Block) usdbHeadRecord {
	return usdbHeadRecord{1, bc.genesisBlock.Hash(), block.NumberU64(), block.Hash(), block.ParentHash(), block.Root()}
}

// Persist independent evidence outside LevelDB so that a lost WAL suffix does
// not silently rewind both the chain and the last published head marker.
func saveUSDBHead(path string, record usdbHeadRecord) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(dir.Name(), ".usdb-head-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(record); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}

// Check before loadLastState, which may otherwise reset missing heads, and
// before a missing state can cause destructive freezer truncation.
func (bc *BlockChain) checkUSDBHead() error {
	path := bc.cacheConfig.USDBDurableHead
	if path == "" {
		return nil
	}
	if !bc.cacheConfig.TrieDirtyDisabled || !filepath.IsAbs(path) {
		return fmt.Errorf("%w: archive mode and an absolute checkpoint path required", ErrUSDBHeadDurability)
	}
	if _, ok := bc.db.NewBatch().(interface{ WriteSync() error }); !ok {
		return fmt.Errorf("%w: database lacks synchronous batches", ErrUSDBHeadDurability)
	}
	data, err := os.ReadFile(path)
	hasCheckpoint := !os.IsNotExist(err)
	if err != nil && hasCheckpoint {
		return fmt.Errorf("%w: read checkpoint: %v", ErrUSDBHeadDurability, err)
	}
	head := rawdb.ReadHeadBlock(bc.db)
	if head == nil || rawdb.ReadCanonicalHash(bc.db, head.NumberU64()) != head.Hash() || !bc.HasState(head.Root()) {
		return fmt.Errorf("%w: missing canonical head or archive state before repair", ErrUSDBHeadDurability)
	}
	header := rawdb.ReadHeadHeader(bc.db)
	fast := rawdb.ReadHeadFastBlockHash(bc.db)
	fastNumber := rawdb.ReadHeaderNumber(bc.db, fast)
	if header == nil || header.Number.Uint64() < head.NumberU64() || fastNumber == nil || *fastNumber < head.NumberU64() ||
		rawdb.ReadCanonicalHash(bc.db, header.Number.Uint64()) != header.Hash() || rawdb.ReadCanonicalHash(bc.db, *fastNumber) != fast ||
		rawdb.ReadBlock(bc.db, fast, *fastNumber) == nil {
		return fmt.Errorf("%w: inconsistent header, full or fast head before repair", ErrUSDBHeadDurability)
	}
	active, err := bc.db.Has(rawdb.USDBDurableHeadKey)
	if err != nil || active != hasCheckpoint {
		return fmt.Errorf("%w: cannot match database activation with external checkpoint (active=%t, missing=%t, err=%v)", ErrUSDBHeadDurability, active, !hasCheckpoint, err)
	}
	if !hasCheckpoint {
		log.Info("Starting USDB local head durability without a previous checkpoint", "number", head.NumberU64(), "hash", head.Hash())
		return nil
	}
	var record usdbHeadRecord
	if err := json.Unmarshal(data, &record); err != nil || record.Version != 1 || record.Genesis != bc.genesisBlock.Hash() || record.Number == 0 {
		return fmt.Errorf("%w: invalid checkpoint or wrong genesis", ErrUSDBHeadDurability)
	}
	log.Info("Checking USDB durable local head", "checkpoint", record.Number, "hash", record.Hash, "header", rawdb.ReadHeadHeaderHash(bc.db), "full", head.Hash(), "fast", rawdb.ReadHeadFastBlockHash(bc.db))
	if head.NumberU64() < record.Number {
		return fmt.Errorf("%w: database head %d below published checkpoint %d (%s)", ErrUSDBHeadDurability, head.NumberU64(), record.Number, record.Hash)
	}
	block := rawdb.ReadBlock(bc.db, record.Hash, record.Number)
	if block == nil || bc.headRecord(block) != record || !bc.HasState(record.Root) ||
		rawdb.ReadTd(bc.db, record.Hash, record.Number) == nil || rawdb.ReadHeader(bc.db, record.Parent, record.Number-1) == nil {
		return fmt.Errorf("%w: checkpoint block or state unavailable at %d (%s)", ErrUSDBHeadDurability, record.Number, record.Hash)
	}
	receipts := rawdb.ReadReceipts(bc.db, record.Hash, record.Number, bc.chainConfig)
	if receipts == nil || types.DeriveSha(receipts, trie.NewStackTrie(nil)) != block.ReceiptHash() ||
		types.DeriveSha(block.Transactions(), trie.NewStackTrie(nil)) != block.TxHash() {
		return fmt.Errorf("%w: checkpoint transaction or receipt mismatch at %d (%s)", ErrUSDBHeadDurability, record.Number, record.Hash)
	}
	canonical := rawdb.ReadCanonicalHash(bc.db, record.Number)
	if canonical == (common.Hash{}) {
		return fmt.Errorf("%w: no canonical block at %d", ErrUSDBHeadDurability, record.Number)
	}
	if canonical != record.Hash {
		// A known former canonical block can be displaced by a valid fork.
		// Never roll back or promote it based on this local marker.
		log.Warn("USDB published block is now on a side chain", "number", record.Number, "previous", record.Hash, "canonical", canonical)
	}
	return nil
}

func (bc *BlockChain) persistUSDBHead(block *types.Block) error {
	started := time.Now()
	batch := bc.headBatch(block)
	if err := batch.Put(rawdb.USDBDurableHeadKey, []byte{1}); err != nil {
		return err
	}
	syncBatch, ok := batch.(interface{ WriteSync() error })
	if !ok {
		return errors.New("missing synchronous batch support")
	}
	if err := syncBatch.WriteSync(); err != nil {
		return fmt.Errorf("sync canonical batch: %w", err)
	}
	if err := saveUSDBHead(bc.cacheConfig.USDBDurableHead, bc.headRecord(block)); err != nil {
		return fmt.Errorf("save local checkpoint: %w", err)
	}
	log.Info("Persisted USDB local canonical head", "number", block.NumberU64(), "hash", block.Hash(), "root", block.Root(), "elapsed", common.PrettyDuration(time.Since(started)))
	bc.publishHead(block)
	return nil
}
