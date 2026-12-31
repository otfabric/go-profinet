// SPDX-License-Identifier: MIT

package alarm

import (
	"testing"
	"time"

	"github.com/otfabric/go-profinet/pnio"
	"github.com/otfabric/go-profinet/vnet"
)

// TestOtherEndpointOfTheStation: a PDU of another endpoint of the peer's
// station (another AR of the same device) ends nothing and delivers
// nothing.
func TestOtherEndpointOfTheStation(t *testing.T) {
	n := vnet.New(9)
	t.Cleanup(func() { _ = n.Close() })
	a, b := newSide(t, n, 0xA), newSide(t, n, 0xB)
	a.open(t, EndpointConfig{LocalRef: 1, RemoteRef: 7, RemoteMAC: b.mac, Timeout: time.Second, Retries: 3})
	stray := b.open(t, EndpointConfig{LocalRef: 8, RemoteRef: 1, RemoteMAC: a.mac, Timeout: time.Second, Retries: 3})
	if err := stray.SendErr(t.Context(), pnio.AbortStatus(pnio.AbortCMITimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := stray.Start(t.Context(), []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); a.mgr.Unknown() < 2; time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("%d PDUs of an unknown sender", a.mgr.Unknown())
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.errs) != 0 || len(a.data) != 0 {
		t.Fatalf("errors %v, data %v", a.errs, a.data)
	}
}
