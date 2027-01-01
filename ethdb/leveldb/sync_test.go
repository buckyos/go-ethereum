//go:build !js
// +build !js

package leveldb

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/syndtr/goleveldb/leveldb/opt"
)

func TestUSDBSyncAcrossJournalRotation(t *testing.T) {
	root := t.TempDir()
	db, err := NewCustom(root, "", func(o *opt.Options) { o.WriteBuffer = 4096 })
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if db != nil {
			db.Close()
		}
	}()
	value := bytes.Repeat([]byte{0x55}, 1024)
	key := func(i int) []byte { return []byte(fmt.Sprintf("block-%03d", i)) }
	for i := 0; i < 64; i++ {
		if err := db.Put(key(i), value); err != nil {
			t.Fatal(err)
		}
	}
	b := db.NewBatchWithSize(64).(*batch)
	if err := b.Put([]byte("head"), key(63)); err != nil {
		t.Fatal(err)
	}
	if err := b.WriteSync(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = NewForOfflineUpgrade(root, true)
	if err != nil {
		t.Fatal(err)
	}
	if head, err := db.Get([]byte("head")); err != nil || !bytes.Equal(head, key(63)) {
		t.Fatal("incorrect head", err)
	}
	for i := 0; i < 64; i++ {
		if got, err := db.Get(key(i)); err != nil || !bytes.Equal(got, value) {
			t.Fatal(i, err)
		}
	}
}

func TestUSDBSyncRejectsUnsafeStorage(t *testing.T) {
	for _, noSync := range []bool{false, true} {
		root := t.TempDir()
		db, err := NewCustom(root, "", func(o *opt.Options) { o.NoSync = noSync })
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if !noSync {
			if err := os.Mkdir(filepath.Join(root, "900000.log"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		b := db.NewBatch().(*batch)
		if err := b.Put([]byte("head"), []byte{1}); err != nil {
			t.Fatal(err)
		}
		if err := b.WriteSync(); err == nil {
			t.Fatal("accepted unsafe storage")
		}
		if ok, err := db.Has([]byte("head")); ok || err != nil {
			t.Fatal("wrote rejected batch", err)
		}
	}
}
