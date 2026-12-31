// SPDX-License-Identifier: MIT

package dcp

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/ethernet"
)

// TestIdentifyNameTakesOnlyTheName: a station that answers a name filter
// it does not match is not the one looked for, though it answers first.
func TestIdentifyNameTakesOnlyTheName(t *testing.T) {
	e := newEnv(t, 1)
	answer := func(ch chan response, src ethernet.MAC, name string) {
		id := Identity{NameOfStation: name, VendorID: 1, DeviceID: 2, Role: RoleIODevice}
		ch <- response{src: src, frame: Frame{Service: ServiceIdentify, Type: TypeResponseSuccess, Blocks: id.Blocks()}}
	}
	for _, right := range []bool{true, false} {
		ch := make(chan response, 2)
		answer(ch, ethernet.MAC{2, 0, 0, 0, 0, 1}, "another")
		if right {
			answer(ch, ethernet.MAC{2, 0, 0, 0, 0, 2}, "pump-7")
		}
		ids, err := e.client.collect(context.Background(), ch, time.After(50*time.Millisecond), 1, 10,
			func(id Identity) bool { return id.NameOfStation == "pump-7" })
		if err != nil || len(ids) != map[bool]int{true: 1, false: 0}[right] {
			t.Fatalf("%v %v", ids, err)
		}
		if right && ids[0].NameOfStation != "pump-7" {
			t.Fatalf("took %q", ids[0].NameOfStation)
		}
	}
	// The whole call: the only station answers with another name.
	e.stations[0].mu.Lock()
	e.stations[0].id.NameOfStation = "dev-a"
	e.stations[0].mu.Unlock()
	if _, err := e.client.IdentifyName(context.Background(), "dev-b", 50*time.Millisecond); !errors.Is(err, profinet.ErrNotFound) {
		t.Fatalf("IdentifyName: %v", err)
	}
}
