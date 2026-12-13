// SPDX-License-Identifier: MIT

package guard

import (
	"bytes"
	"runtime"
	"strconv"
	"sync"
	"time"
)

// goid returns the ID of the calling goroutine, which the runtime prints
// as the first line of its stack ("goroutine 18 [running]:"); 0 if it
// cannot be read. Exec and Queue record the goroutines that run
// application code, so that a Close called from that code can tell that
// it runs on one of them and not wait for itself. The ID identifies a
// goroutine for its lifetime only; nothing else is derived from it.
func goid() uint64 {
	var buf [64]byte
	b := buf[:runtime.Stack(buf[:], false)]
	b, ok := bytes.CutPrefix(b, []byte("goroutine "))
	if !ok {
		return 0
	}
	i := bytes.IndexByte(b, ' ')
	if i < 0 {
		return 0
	}
	id, err := strconv.ParseUint(string(b[:i]), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// Until waits for ch to close, at most until end, and reports whether it
// closed. Close methods use it to derive every wait from one end time.
func Until(ch <-chan struct{}, end time.Time) bool {
	select {
	case <-ch:
		return true
	default:
	}
	t := time.NewTimer(time.Until(end))
	defer t.Stop()
	select {
	case <-ch:
		return true
	case <-t.C:
		return false
	}
}

// Waited returns a channel closed once wg's counter is zero, for Until.
// The goroutine that waits ends then; while it has not, it is the only
// one left of a Close that stopped waiting for wg.
func Waited(wg *sync.WaitGroup) <-chan struct{} {
	return Ran(wg.Wait)
}

// Ran runs f on a goroutine of its own and returns a channel closed when
// f has returned, for Until: Close methods bound in this way a close of
// a library component that waits for its own goroutines.
func Ran(f func()) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		f()
	}()
	return ch
}
