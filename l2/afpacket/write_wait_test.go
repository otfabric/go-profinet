// SPDX-License-Identifier: MIT

//go:build linux

package afpacket

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/ethernet"
)

// skip skips a test whose interfaces are not there, or fails it when
// PROFINET_L2_REQUIRE is set: CI sets the interfaces up, and a test skipped
// there would go unnoticed.
func skip(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("PROFINET_L2_REQUIRE") != "" {
		t.Fatal(why)
	}
	t.Skip(why)
}

// TestWriteWaitsWithinItsContext: an interface that takes no frames holds
// a writer no longer than its context and maxWriteWait, and later writers
// not at all until it takes frames again.
func TestWriteWaitsWithinItsContext(t *testing.T) {
	a, b := pair(t)
	var full atomic.Bool
	send := a.writeFn
	a.writeFn = func(fd uintptr) bool {
		if full.Load() {
			a.werr = syscall.EAGAIN // the send buffer has no room
			return a.wtry
		}
		return send(fd)
	}
	f := ethernet.Frame{Dst: b.HardwareAddr(), Src: a.HardwareAddr(), EtherType: ethernet.EtherTypeProfinet, Payload: []byte{0xFE, 0xFD, 1}}
	write := func(ctx context.Context) (time.Duration, error) {
		start := time.Now()
		err := a.WriteFrame(ctx, f.Encode())
		return time.Since(start), err
	}
	full.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	if d, err := write(ctx); !errors.Is(err, context.Canceled) || d >= maxWriteWait {
		t.Errorf("a cancelled write: %v after %s", err, d)
	}
	// The wait of that writer says nothing about the interface: the next
	// one has its own, and only then is it known to be stalled.
	if d, err := write(context.Background()); !errors.Is(err, profinet.ErrTimeout) || d < maxWriteWait {
		t.Errorf("a write after a cancelled one: %v after %s", err, d)
	}
	for range 100 {
		if d, err := write(context.Background()); !errors.Is(err, profinet.ErrTimeout) || d >= maxWriteWait {
			t.Fatalf("a write to a stalled interface: %v after %s", err, d)
		}
	}
	full.Store(false)
	if _, err := write(context.Background()); err != nil {
		t.Fatalf("after the stall: %v", err)
	}
	recv(t, b, ethernet.EtherTypeProfinet)
	full.Store(true)
	if d, err := write(context.Background()); !errors.Is(err, profinet.ErrTimeout) || d < maxWriteWait || d > 20*maxWriteWait {
		t.Errorf("a new stall: %v after %s", err, d)
	}
	full.Store(false)
	if _, err := write(context.Background()); err != nil {
		t.Fatalf("after the second stall: %v", err)
	}
	// A writer that waits for its turn has its context too.
	a.writeSem <- struct{}{}
	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := write(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a write that waits for another: %v", err)
	}
	go func() { time.Sleep(10 * time.Millisecond); _ = a.Close() }()
	if _, err := write(context.Background()); !errors.Is(err, profinet.ErrClosed) {
		t.Errorf("a write that waits while the port closes: %v", err)
	}
	<-a.writeSem
}

// TestOpenReceivesFromItsInterface: a port returns no frame that arrived
// on another interface while it was opened.
func TestOpenReceivesFromItsInterface(t *testing.T) {
	c, d := os.Getenv("PROFINET_L2_IFACE_C"), os.Getenv("PROFINET_L2_IFACE_D")
	a, _ := pair(t)
	if c == "" || d == "" {
		skip(t, "real Layer 2 test: set PROFINET_L2_IFACE_C and PROFINET_L2_IFACE_D (see scripts/l2-test.sh)")
	}
	other, err := Open(d, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	const marked = ethernet.EtherType(0x88B5) // for experiments (IEEE 802)
	go func() {
		defer close(done)
		f := ethernet.Frame{Dst: ethernet.Broadcast, Src: other.HardwareAddr(), EtherType: marked, Payload: []byte{1}}
		for b := f.Encode(); ctx.Err() == nil; {
			_ = other.WriteFrame(ctx, b)
		}
	}()
	defer func() { cancel(); <-done }()
	buf := make([]byte, 2000)
	for i := range 1000 {
		p, err := Open(a.Name(), Options{})
		if err != nil {
			t.Fatal(err)
		}
		rctx, stop := context.WithTimeout(ctx, 2*time.Millisecond)
		for {
			n, err := p.ReadFrame(rctx, buf)
			if err != nil {
				break
			}
			if f, err := ethernet.Decode(buf[:n]); err == nil && f.EtherType == marked {
				t.Errorf("open %d: a frame of %s", i, c)
				break
			}
		}
		stop()
		_ = p.Close()
		if t.Failed() {
			return
		}
	}
}
