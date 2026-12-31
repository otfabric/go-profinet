// SPDX-License-Identifier: MIT

package pnio

import (
	"bytes"
	"testing"
)

// TestSlicesEndAtTheirItem: an application that appends to the data of an
// item, or to the body of a block, does not write into the next one.
func TestSlicesEndAtTheirItem(t *testing.T) {
	msg := AppendWriteMultiple(nil, []WriteMultipleItem{
		{Header: WriteReq{Index: 1}, Data: []byte{1, 2, 3, 4}},
		{Header: WriteReq{Index: 2}, Data: []byte{5, 6, 7, 8}},
	})
	before := bytes.Clone(msg)
	items, err := SplitWriteMultiple(msg)
	if err != nil {
		t.Fatal(err)
	}
	_ = append(items[0].Data, 0xEE)
	blk, _, err := ReadBlock(msg)
	if err != nil {
		t.Fatal(err)
	}
	_ = append(blk.Body, 0xEE)
	r := reader{b: msg}
	_ = append(r.bytes(4), 0xEE)
	if !bytes.Equal(msg, before) {
		t.Error("an append changed the octets after the item")
	}
}
