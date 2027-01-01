// This opt-in harness runs in a disposable VM. The observer outside the VM
// retains the stdout acknowledgements and controls the forced stop.
package core

import (
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

func TestUSDBVMHead(t *testing.T) {
	dir, mode := os.Getenv("USDB_VM_HEAD_DIR"), os.Getenv("USDB_VM_HEAD_MODE")
	if dir == "" && mode == "" {
		t.Skip("requires an external observer and a disposable VM")
	}
	if !filepath.IsAbs(dir) || (mode != "write" && mode != "read") {
		t.Fatal("specify absolute USDB_VM_HEAD_DIR and mode write or read")
	}
	if mode == "write" {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		// The fixture identity must itself survive the external interruption.
		f, err := os.OpenFile(filepath.Join(dir, "experiment"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.WriteString("usdb-vm-head-v1"); err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		for _, path := range []string{dir, filepath.Dir(dir)} {
			d, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			err = d.Sync()
			if closeErr := d.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
		}
	} else if data, err := os.ReadFile(filepath.Join(dir, "experiment")); err != nil || string(data) != "usdb-vm-head-v1" {
		t.Fatal("not a test fixture")
	}
	type writer struct {
		name        string
		chain       *BlockChain
		blocks      types.Blocks
		commitFirst func(*types.Block)
	}
	var writers []writer
	enc := json.NewEncoder(os.Stdout)
	for _, name := range []string{"default", "durable"} {
		path := filepath.Join(dir, name)
		if mode == "write" {
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		} else if _, err := os.Stat(filepath.Join(path, "db", "CURRENT")); err != nil {
			t.Fatal(err)
		}
		engine := ethash.NewFullFaker()
		defer engine.Close()
		kv, db := openHeadDB(t, path)
		defer db.Close()
		checkpoint := filepath.Join(path, "checkpoint.json")
		if mode == "read" {
			hash := rawdb.ReadHeadBlockHash(db)
			height := rawdb.ReadHeaderNumber(db, hash)
			if height == nil || *height == 0 || rawdb.ReadHeadHeaderHash(db) != hash || rawdb.ReadHeadFastBlockHash(db) != hash {
				t.Fatal("raw head mismatch", name)
			}
			for i := uint64(1); i <= *height; i++ {
				h := rawdb.ReadCanonicalHash(db, i)
				b := rawdb.ReadBlock(db, h, i)
				rc := rawdb.ReadRawReceipts(db, h, i)
				if b == nil || b.Hash() != h || b.ParentHash() != rawdb.ReadCanonicalHash(db, i-1) || len(b.Transactions()) != 1 || len(rc) != 1 || rc[0].Status != 1 || types.DeriveSha(rc, trie.NewStackTrie(nil)) != b.ReceiptHash() || !rawdb.HasTrieNode(db, b.Root()) {
					t.Fatalf("%s at %d", name, i)
				}
				idx := rawdb.ReadTxLookupEntry(db, b.Transactions()[0].Hash())
				if idx == nil || *idx != i {
					t.Fatal("bad index")
				}
				if err := enc.Encode([]interface{}{name, i, h.Hex()}); err != nil {
					t.Fatal(err)
				}
			}
			if name == "default" {
				checkpoint = ""
			} else if _, err := os.Stat(checkpoint); err != nil {
				t.Fatal(err)
			}
			bc := openHeadChainWithCheckpoint(t, db, engine, true, checkpoint)
			defer bc.Stop()
			head := bc.CurrentBlock()
			st, err := bc.StateAt(head.Root())
			if err != nil || head.Hash() != hash || st.GetBalance(headRecipient).Cmp(new(big.Int).SetUint64(*height)) != 0 {
				t.Fatal("bad state")
			}
			t.Logf("%s recovered raw and repaired head=%d hash=%s balance=%s", name, *height, hash, st.GetBalance(headRecipient))
			continue
		}
		bc, blocks := headFixture(t, db, engine, true, 512)
		defer bc.Stop()
		if name == "durable" {
			bc.cacheConfig.USDBDurableHead = checkpoint
		}
		// Both databases start from a synced genesis. No background test sync
		// takes place after block 1 on the default branch.
		syncTestHead(t, kv, bc.Genesis())
		writers = append(writers, writer{name, bc, blocks, func(b *types.Block) { syncTestHead(t, kv, b) }})
	}
	if mode == "read" {
		return
	}
	for i := 0; i < 512; i++ {
		for _, w := range writers {
			b := w.blocks[i]
			writeLocalHead(t, w.chain, b)
			if i == 0 {
				w.commitFirst(b)
			}
			if err := enc.Encode([]interface{}{w.name, i + 1, b.Hash().Hex()}); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("experiment ended without an external interruption")
}
