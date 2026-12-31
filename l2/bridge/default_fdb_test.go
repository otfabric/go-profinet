// SPDX-License-Identifier: MIT

package bridge

import (
	"testing"

	"github.com/otfabric/go-profinet/ethernet"
)

// TestDefaultMaxFDB: a bridge learns DefaultMaxFDB stations and no more.
func TestDefaultMaxFDB(t *testing.T) {
	e := newEnv(t, 2, Config{})
	for i := range DefaultMaxFDB + 10 {
		e.b.learn(ethernet.MAC{2, 0xBB, 0, 0, byte(i >> 8), byte(i)}, 0)
		if want := min(i+1, DefaultMaxFDB); i >= DefaultMaxFDB-2 {
			e.b.mu.RLock()
			got := len(e.b.fdb)
			e.b.mu.RUnlock()
			if got != want {
				t.Fatalf("%d stations learned of %d, want %d", got, i+1, want)
			}
		}
	}
}
