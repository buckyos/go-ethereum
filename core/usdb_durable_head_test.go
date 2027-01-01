package core

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/params"
)

func TestUSDBDurableHeadRestart(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "head.json")
	engine := ethash.NewFullFaker()
	defer engine.Close()
	_, db := openHeadDB(t, root)
	bc, blocks := headFixture(t, db, engine, true, 4)
	bc.cacheConfig.USDBDurableHead = path
	if err := bc.checkUSDBHead(); err != nil {
		t.Fatal(err)
	}
	for _, block := range blocks {
		writeLocalHead(t, bc, block)
	}
	if err := bc.checkUSDBHead(); err != nil {
		t.Fatal(err)
	}
	bc.Stop()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, db = openHeadDB(t, root)
	defer db.Close()
	bc = openHeadChainWithCheckpoint(t, db, engine, true, path)
	defer bc.Stop()
	if bc.CurrentBlock().Hash() != blocks[3].Hash() {
		t.Fatal("lost durable head")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("checkpoint permissions: %v %v", info, err)
	}
}

func TestUSDBDurableHeadGuards(t *testing.T) {
	for _, failure := range []string{"corrupt", "rollback", "root", "parent", "genesis", "state", "full", "no-head", "header", "fast", "missing", "activation", "receipts", "bad-receipts", "td"} {
		t.Run(failure, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "head.json")
			engine := ethash.NewFullFaker()
			defer engine.Close()
			_, db := openHeadDB(t, root)
			defer db.Close()
			bc, blocks := headFixture(t, db, engine, true, 3)
			bc.cacheConfig.USDBDurableHead = path
			for _, block := range blocks {
				writeLocalHead(t, bc, block)
			}
			r := bc.headRecord(blocks[2])
			bc.Stop()
			switch failure {
			case "corrupt":
				if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "rollback":
				rawdb.WriteHeadBlockHash(db, blocks[0].Hash())
			case "no-head":
				rawdb.WriteHeadBlockHash(db, common.Hash{})
			case "header":
				rawdb.WriteHeadHeaderHash(db, blocks[0].Hash())
			case "fast":
				rawdb.WriteHeadFastBlockHash(db, blocks[0].Hash())
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "activation":
				if err := db.Delete(rawdb.USDBDurableHeadKey); err != nil {
					t.Fatal(err)
				}
			case "receipts":
				rawdb.DeleteReceipts(db, r.Hash, r.Number)
			case "bad-receipts":
				rawdb.WriteReceipts(db, r.Hash, r.Number, types.Receipts{&types.Receipt{Status: 0}})
			case "td":
				rawdb.DeleteTd(db, r.Hash, r.Number)
			case "state":
				rawdb.DeleteTrieNode(db, r.Root)
			case "root", "parent", "genesis":
				switch failure {
				case "root":
					r.Root = common.Hash{}
				case "parent":
					r.Parent = common.Hash{}
				case "genesis":
					r.Genesis = common.Hash{}
				}
				if err := saveUSDBHead(path, r); err != nil {
					t.Fatal(err)
				}
			}
			before := rawdb.ReadHeadBlockHash(db)
			cfg := &CacheConfig{USDBDurableHead: path, TrieDirtyDisabled: failure != "full"}
			got, err := NewBlockChain(db, cfg, params.TestChainConfig, engine, vm.Config{}, nil, nil)
			if got != nil {
				got.Stop()
			}
			if !errors.Is(err, ErrUSDBHeadDurability) || before != rawdb.ReadHeadBlockHash(db) {
				t.Fatalf("expected refusal before repair: %v", err)
			}
		})
	}
}

func TestUSDBDurableHeadDisplacedByPeer(t *testing.T) {
	root := t.TempDir()
	engine := ethash.NewFullFaker()
	defer engine.Close()
	_, db := openHeadDB(t, root)
	defer db.Close()
	bc, _ := headFixture(t, db, engine, true, 1)
	defer bc.Stop()
	bc.cacheConfig.USDBDurableHead = filepath.Join(root, "head.json")
	// Empty local blocks are common. A longer competing chain must still win.
	local, _ := GenerateChain(params.TestChainConfig, bc.Genesis(), engine, db, 1, nil)
	writeLocalHead(t, bc, local[0])
	if err := bc.checkUSDBHead(); err != nil {
		t.Fatal(err)
	}
	peer, _ := GenerateChain(params.TestChainConfig, bc.Genesis(), engine, db, 3, func(_ int, g *BlockGen) {
		g.SetExtra([]byte("peer"))
	})
	if _, err := bc.InsertChain(peer); err != nil {
		t.Fatal(err)
	}
	if err := bc.checkUSDBHead(); err != nil || bc.CurrentBlock().Hash() != peer[2].Hash() ||
		rawdb.ReadCanonicalHash(db, 1) != peer[0].Hash() {
		t.Fatalf("expected peer chain to stay canonical: %v", err)
	}
}

type faultingHeadDB struct{ ethdb.Database }
type faultingHeadBatch struct{ ethdb.Batch }

func (db faultingHeadDB) NewBatch() ethdb.Batch { return faultingHeadBatch{db.Database.NewBatch()} }
func (b faultingHeadBatch) WriteSync() error    { return errors.New("simulated sync error") }

func TestUSDBDurableHeadFailureStopsPublication(t *testing.T) {
	for _, fail := range []string{"batch", "checkpoint"} {
		t.Run(fail, func(t *testing.T) {
			root := t.TempDir()
			engine := ethash.NewFullFaker()
			defer engine.Close()
			_, db := openHeadDB(t, root)
			defer db.Close()
			if fail == "batch" {
				db = faultingHeadDB{db}
			}
			bc, blocks := headFixture(t, db, engine, true, 1)
			defer bc.Stop()
			bc.cacheConfig.USDBDurableHead = filepath.Join(root, "missing", "head")
			events := make(chan ChainHeadEvent, 2)
			sub := bc.SubscribeChainHeadEvent(events)
			defer sub.Unsubscribe()
			old := bc.CurrentBlock()
			st, err := bc.StateAt(old.Root())
			if err != nil {
				t.Fatal(err)
			}
			receipts, logs, _, err := bc.processor.Process(blocks[0], st, vm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			status, err := bc.WriteBlockAndSetHead(blocks[0], receipts, logs, st, true)
			if status != NonStatTy || !errors.Is(err, ErrUSDBHeadDurability) || bc.CurrentBlock() != old || len(events) != 0 || !bc.insertStopped() {
				t.Fatalf("unsafe head after %s: %v %v", fail, status, err)
			}
			if _, err := bc.WriteBlockAndSetHead(blocks[0], receipts, logs, st, true); !errors.Is(err, errChainStopped) {
				t.Fatal("write after failure", err)
			}
		})
	}
}

func TestUSDBDurableHeadLocalOnly(t *testing.T) {
	root := t.TempDir()
	engine := ethash.NewFullFaker()
	defer engine.Close()
	_, db := openHeadDB(t, root)
	defer db.Close()
	bc, blocks := headFixture(t, db, engine, true, 2)
	defer bc.Stop()
	path := filepath.Join(root, "sync")
	bc.cacheConfig.USDBDurableHead = path
	if _, err := bc.InsertChain(types.Blocks{blocks[0]}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("peer import touched local marker: %v", err)
	}
	writeLocalHead(t, bc, blocks[1])
	if err := bc.checkUSDBHead(); err != nil {
		t.Fatal(err)
	}
}
