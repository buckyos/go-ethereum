//go:build !js
// +build !js

package leveldb

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/syndtr/goleveldb/leveldb/opt"
)

// WriteSync commits the head batch after preceding block, receipt and trie
// batches. goleveldb closes the previous journal without syncing it when it
// rotates. A Sync write to the new journal alone does not cover that prefix.
// A frozen journal is only removed after its table and manifest are committed.
func (b *batch) WriteSync() error {
	if b.path == "" || b.noSync {
		return errors.New("synchronous batch requires a sync-enabled file database")
	}
	dir, err := os.Open(b.path)
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		// Skip non-journal files, including operator logs.
		if !isJournal(name) {
			continue
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("invalid journal type: %s", name)
		}
		f, err := os.OpenFile(filepath.Join(b.path, name), os.O_RDWR, 0)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		err = f.Sync()
		closeErr := f.Close()
		if err != nil {
			return fmt.Errorf("sync previous journal %s: %w", name, err)
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if err := dir.Sync(); err != nil {
		return err
	}
	if err := b.db.Write(b.b, &opt.WriteOptions{Sync: true, NoWriteMerge: true}); err != nil {
		return err
	}
	return dir.Sync()
}

func isJournal(name string) bool {
	if len(name) <= 4 || filepath.Ext(name) != ".log" {
		return false
	}
	for _, c := range name[:len(name)-4] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
