// SPDX-License-Identifier: MIT

package store

import (
	"context"
	"errors"
	"testing"

	"github.com/otfabric/go-profinet"
)

// TestDefaultMaxValueSize: a Dir takes a value of DefaultMaxValueSize
// octets and refuses one more.
func TestDefaultMaxValueSize(t *testing.T) {
	d := openDir(t, DirOptions{NoSync: true})
	b := make([]byte, DefaultMaxValueSize+1)
	if err := d.Save(context.Background(), "k", b[:DefaultMaxValueSize]); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	if err := d.Save(context.Background(), "k", b); !errors.Is(err, profinet.ErrResourceExhausted) && !errors.Is(err, profinet.ErrInvalidConfig) {
		t.Errorf("one octet more: %v", err)
	}
	if v, err := d.Load(context.Background(), "k"); err != nil || len(v) != DefaultMaxValueSize {
		t.Errorf("%d octets kept, %v", len(v), err)
	}
}
