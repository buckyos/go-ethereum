// Experiments for the local miner's storage path. A killed process leaves the
// host page cache alive. The lost WAL tail case is separate fault injection.
package core

import (
	"bytes"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/leveldb"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
)

var headRecipient = common.Address{0x42}

func openHeadDB(t testing.TB, root string) (*leveldb.Database, ethdb.Database) {
	t.Helper()
	kv, err := leveldb.New(filepath.Join(root, "db"), 16, 16, "", false)
	if err != nil {
		t.Fatal(err)
	}
	db, err := rawdb.NewDatabaseWithFreezer(kv, filepath.Join(root, "ancient"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	return kv, db
}

func openHeadChain(t testing.TB, db ethdb.Database, engine *ethash.Ethash, archive bool) *BlockChain {
	t.Helper()
	return openHeadChainWithCheckpoint(t, db, engine, archive, "")
}

func openHeadChainWithCheckpoint(t testing.TB, db ethdb.Database, engine *ethash.Ethash, archive bool, checkpoint string) *BlockChain {
	t.Helper()
	cfg := &CacheConfig{USDBDurableHead: checkpoint, TrieCleanLimit: 16, TrieDirtyLimit: 16, TrieDirtyDisabled: archive, TrieTimeLimit: time.Hour, SnapshotLimit: 16, SnapshotWait: true}
	bc, err := NewBlockChain(db, cfg, params.TestChainConfig, engine, vm.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return bc
}

func headFixture(t testing.TB, db ethdb.Database, engine *ethash.Ethash, archive bool, count int) (*BlockChain, types.Blocks) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	spec := &Genesis{Config: params.TestChainConfig, BaseFee: big.NewInt(params.InitialBaseFee),
		Alloc: GenesisAlloc{sender: {Balance: big.NewInt(1e18)}}}
	spec.MustCommit(db)
	bc := openHeadChain(t, db, engine, archive)
	// Build on a separate in-memory database so GenerateChain cannot
	// accidentally persist the state under test.
	mem := rawdb.NewMemoryDatabase()
	blocks, _ := GenerateChain(params.TestChainConfig, spec.MustCommit(mem), engine, mem, count, func(i int, b *BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(uint64(i), headRecipient, big.NewInt(1), 21000, big.NewInt(2e9), nil), types.HomesteadSigner{}, key)
		if err != nil {
			t.Fatal(err)
		}
		b.AddTx(tx)
	})
	mem.Close()
	return bc, blocks
}

func writeLocalHead(t testing.TB, bc *BlockChain, block *types.Block) {
	t.Helper()
	state, err := bc.StateAt(bc.CurrentBlock().Root())
	if err != nil {
		t.Fatal(err)
	}
	receipts, logs, _, err := bc.processor.Process(block, state, vm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if state.IntermediateRoot(true) != block.Root() {
		t.Fatal("state mismatch")
	}
	status, err := bc.WriteBlockAndSetHead(block, receipts, logs, state, true)
	if status != CanonStatTy || err != nil {
		t.Fatalf("write status=%v err=%v", status, err)
	}
}

func syncTestHead(t testing.TB, kv *leveldb.Database, block *types.Block) {
	t.Helper()
	// This is an extra synchronous test write, not a production commit protocol.
	if err := kv.PutSync([]byte("test-head-barrier"), block.Hash().Bytes()); err != nil {
		t.Fatal(err)
	}
}

type headExperiment struct {
	name                                             string
	archive, clean, barrier, dropTail, snapshotAtOne bool
	usdbFull                                         bool
	stored, recovered                                uint64
}

func TestUSDBHeadDurability(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Unix signal termination")
	}
	for _, tc := range []headExperiment{
		{name: "full-stop", clean: true, snapshotAtOne: true, stored: 4, recovered: 4},
		{name: "full-kill", snapshotAtOne: true, stored: 4, recovered: 1},
		{name: "full-kill-genesis-snapshot", stored: 4, recovered: 0},
		{name: "full-usdb-latest-trie", usdbFull: true, stored: 4, recovered: 1},
		{name: "full-kill-sync-only", barrier: true, snapshotAtOne: true, stored: 4, recovered: 1},
		{name: "archive-stop", archive: true, clean: true, stored: 4, recovered: 4},
		{name: "archive-kill", archive: true, stored: 4, recovered: 4},
		{name: "archive-kill-sync", archive: true, barrier: true, stored: 4, recovered: 4},
		{name: "archive-simulated-lost-tail", archive: true, dropTail: true, stored: 1, recovered: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := ethash.NewFullFaker()
			defer engine.Close()
			if root := os.Getenv("USDB_TEST_HEAD_CHILD"); root != "" {
				if err := os.Mkdir(filepath.Join(root, "db"), 0700); err != nil {
					t.Fatal(err)
				}
				kv, db := openHeadDB(t, root)
				bc, blocks := headFixture(t, db, engine, tc.archive, 4)
				for _, block := range blocks {
					writeLocalHead(t, bc, block)
					if block.NumberU64() == 1 && !tc.archive {
						if err := bc.stateCache.TrieDB().Commit(block.Root(), true, nil); err != nil {
							t.Fatal(err)
						}
					}
					// Pin a matching snapshot disk layer for the full-mode control.
					// Otherwise repair must also rewind to the genesis snapshot.
					if block.NumberU64() == 1 && tc.snapshotAtOne {
						if err := bc.snaps.Cap(block.Root(), 0); err != nil {
							t.Fatal(err)
						}
					}
					if block.NumberU64() == 1 || tc.barrier {
						syncTestHead(t, kv, block)
					}
					if tc.dropTail && block.NumberU64() == 1 {
						captureHeadWAL(t, root)
					}
				}
				if tc.clean {
					bc.Stop()
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err := os.WriteFile(filepath.Join(root, "tip"), blocks[3].Hash().Bytes(), 0600); err != nil {
					t.Fatal(err)
				}
				self, err := os.FindProcess(os.Getpid())
				if err != nil {
					t.Fatal(err)
				}
				t.Fatal(self.Kill())
			}
			root := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestUSDBHeadDurability$/^"+tc.name+"$")
			cmd.Env = append(os.Environ(), "USDB_TEST_HEAD_CHILD="+root)
			output, err := cmd.CombinedOutput()
			if (tc.clean && err != nil) || (!tc.clean && (cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != -1)) {
				t.Fatalf("child failed: %v %s", err, output)
			}
			tip, err := os.ReadFile(filepath.Join(root, "tip"))
			if !tc.clean && (err != nil || len(tip) != common.HashLength) {
				t.Fatalf("child did not reach canonical tip: %v %s", err, output)
			}
			if tc.dropTail {
				restoreHeadWAL(t, root)
			}
			_, db := openHeadDB(t, root)
			defer db.Close()
			hash := rawdb.ReadCanonicalHash(db, tc.stored)
			if hash == (common.Hash{}) || rawdb.ReadHeadHeaderHash(db) != hash || rawdb.ReadHeadBlockHash(db) != hash || rawdb.ReadHeadFastBlockHash(db) != hash {
				t.Fatal("unexpected raw header, block or fast head before chain repair")
			}
			if !tc.clean && !tc.dropTail && hash != common.BytesToHash(tip) {
				t.Fatal("canonical tip changed")
			}
			for i := uint64(1); i <= tc.stored; i++ {
				h := rawdb.ReadCanonicalHash(db, i)
				b := rawdb.ReadBlock(db, h, i)
				receipts := rawdb.ReadRawReceipts(db, h, i)
				if b == nil || b.Hash() != h || b.ParentHash() != rawdb.ReadCanonicalHash(db, i-1) || len(b.Transactions()) != 1 ||
					len(receipts) != 1 || receipts[0].Status != types.ReceiptStatusSuccessful ||
					types.DeriveSha(receipts, trie.NewStackTrie(nil)) != b.ReceiptHash() {
					t.Fatalf("missing block, tx or receipt at %d", i)
				}
				// Disk state is independent of the canonical head and snapshot.
				if want := tc.archive || i == 1 || (tc.clean && i >= tc.stored-1); rawdb.HasTrieNode(db, b.Root()) != want {
					t.Fatalf("unexpected raw state availability at %d, want %v", i, want)
				}
				if index := rawdb.ReadTxLookupEntry(db, b.Transactions()[0].Hash()); index == nil || *index != i {
					t.Fatalf("missing tx index at %d", i)
				}
			}
			barrier, err := db.Get([]byte("test-head-barrier"))
			if err != nil {
				t.Fatal(err)
			}
			checkpoint := uint64(1)
			if tc.barrier {
				checkpoint = tc.stored
			}
			if common.BytesToHash(barrier) != rawdb.ReadCanonicalHash(db, checkpoint) {
				t.Fatal("test barrier does not match canonical hash")
			}
			if tc.dropTail && (rawdb.ReadBlock(db, common.BytesToHash(tip), 4) != nil || rawdb.ReadCanonicalHash(db, 4) != (common.Hash{})) {
				t.Fatal("lost suffix unexpectedly present")
			}
			var bc *BlockChain
			if tc.usdbFull {
				config := *params.TestChainConfig
				config.USDB = params.USDBChainConfig.USDB
				cfg := &CacheConfig{TrieCleanLimit: 16, TrieDirtyLimit: 16, SnapshotLimit: 16, SnapshotWait: true}
				bc, err = NewBlockChain(db, cfg, &config, engine, vm.Config{}, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				bc = openHeadChain(t, db, engine, tc.archive)
			}
			defer bc.Stop()
			head := bc.CurrentBlock()
			t.Logf("test sync=%d (%s), raw H/B/F=%d/%d/%d (%s), reopened H/B/F=%d/%d/%d (%s)",
				checkpoint, common.BytesToHash(barrier), tc.stored, tc.stored, tc.stored, hash,
				bc.CurrentHeader().Number, head.NumberU64(), bc.CurrentFastBlock().NumberU64(), head.Hash())
			if bc.CurrentHeader().Number.Uint64() != tc.stored || bc.CurrentFastBlock().NumberU64() != tc.stored || head.NumberU64() != tc.recovered {
				t.Fatalf("expected recovered block %d", tc.recovered)
			}
			state, err := bc.StateAt(head.Root())
			if err != nil || state.GetBalance(headRecipient).Cmp(new(big.Int).SetUint64(tc.recovered)) != 0 {
				t.Fatalf("unexpected recipient state: %v", err)
			}
		})
	}
}

// This tiny fixture uses one WAL without rotation. Refuse to model tail loss
// across compaction, rotation or a changed prefix. Only touch its scratch file.
func headWAL(t *testing.T, root string) (string, []byte) {
	files, err := filepath.Glob(filepath.Join(root, "db", "*.log"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one WAL: %v %v", files, err)
	}
	buf, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	return files[0], buf
}

func captureHeadWAL(t *testing.T, root string) {
	_, prefix := headWAL(t, root)
	if err := os.WriteFile(filepath.Join(root, "prefix"), prefix, 0600); err != nil {
		t.Fatal(err)
	}
}

func restoreHeadWAL(t *testing.T, root string) {
	path, wal := headWAL(t, root)
	prefix, err := os.ReadFile(filepath.Join(root, "prefix"))
	if err != nil || len(prefix) == 0 || len(prefix) >= len(wal) || !bytes.HasPrefix(wal, prefix) {
		t.Fatal("unexpected WAL layout")
	}
	if err := os.Truncate(path, int64(len(prefix))); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkUSDBArchiveHead excludes chain generation, opening, and shutdown.
// Measure on the intended filesystem with a fixed iteration count, e.g.
// -benchtime=256x. Each iteration reexecutes a transfer and writes its head.
func BenchmarkUSDBArchiveHead(b *testing.B) {
	for _, interval := range []int{0, 8, 1, -1} {
		name := fmt.Sprintf("sync-every-%d", interval)
		if interval == -1 {
			name = "durable-local-head"
		}
		b.Run(name, func(b *testing.B) {
			b.StopTimer()
			engine := ethash.NewFullFaker()
			defer engine.Close()
			root := b.TempDir()
			kv, db := openHeadDB(b, root)
			defer db.Close()
			bc, blocks := headFixture(b, db, engine, true, b.N)
			defer bc.Stop()
			if interval == -1 {
				bc.cacheConfig.USDBDurableHead = filepath.Join(root, "checkpoint.json")
			}
			b.ResetTimer()
			b.StartTimer()
			for _, block := range blocks {
				writeLocalHead(b, bc, block)
				if interval > 0 && block.NumberU64()%uint64(interval) == 0 {
					syncTestHead(b, kv, block)
				}
			}
			b.StopTimer()
		})
	}
}
