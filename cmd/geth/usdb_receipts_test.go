package main

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"
)

type receiptFreezer struct {
	ethdb.Database
	rows [][]byte
}

func (db receiptFreezer) Ancients() (uint64, error) { return uint64(len(db.rows)), nil }
func (db receiptFreezer) Ancient(kind string, i uint64) ([]byte, error) {
	if kind != "receipts" || i >= uint64(len(db.rows)) {
		return nil, errors.New("unexpected lookup")
	}
	return db.rows[i], nil
}

func TestUSDBFreezerReceiptFormat(t *testing.T) {
	empty := []byte{0xc0}
	legacy, err := rlp.EncodeToBytes([]interface{}{[]interface{}{uint64(1), uint64(21000), common.Hash{}, common.Address{}, [][]byte{}, uint64(21000)}})
	if err != nil {
		t.Fatal(err)
	}
	current := []byte{0xc4, 0xc3, 1, 2, 0xc0}
	for _, tc := range []struct {
		name            string
		rows            [][]byte
		start, idx      uint64
		legacy, invalid bool
	}{
		{"genesis", [][]byte{empty}, 0, 0, false, false},
		{"only-empty", [][]byte{nil, empty, empty}, 0, 0, false, false},
		{"hint", [][]byte{nil, empty, current}, 1, 2, false, false},
		{"legacy", [][]byte{nil, empty, legacy}, 0, 2, true, false},
		{"malformed", [][]byte{empty, {0xff}}, 0, 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, i, err := dbHasLegacyReceipts(receiptFreezer{rows: tc.rows}, tc.start)
			if got != tc.legacy || i != tc.idx || (err != nil) != tc.invalid {
				t.Fatalf("legacy=%t index=%d err=%v", got, i, err)
			}
		})
	}
}
