// SPDX-License-Identifier: MIT

package dcp

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/ethernet"
	"github.com/otfabric/go-profinet/internal/guard"
	"github.com/otfabric/go-profinet/internal/logx"
)

// SetAllowlist restricts the Set blocks a [Client] sends
// (ClientOptions.Allowed): a local measure of the application, checked
// before anything is sent. A Set request with a block outside Blocks is
// refused as a whole with a *NotAllowedError (profinet.ErrNotAllowed);
// the device sees nothing.
//
// It covers every Set of the client: Set, SetName, SetIP, SetDHCP, Signal
// and ResetToFactory. The transaction brackets Control/Start and
// Control/Stop, which change nothing, are not checked. Identify and Get,
// which read, are not covered: DCP answers them to whoever asks.
//
// A nil *SetAllowlist (the default) restricts nothing. A SetAllowlist
// with no Blocks allows no Set.
type SetAllowlist struct {
	// Blocks are the blocks (option and suboption) a Set may carry, for
	// example DeviceName and IPParameter. A DHCP option is the block of
	// its code (DHCPParameter.BlockID).
	Blocks []BlockID
	// Refused receives a fact for each Set request the allow-list
	// refused. Every Set of a Client is a call of the application (the
	// Client sends none of its own), so it is reported on a goroutine
	// that the call waits for until Refused returns, the call's context
	// ends or the Client closes; then the call returns its refusal, and
	// Refused goes on on its own, counted in Client.Callbacks as
	// abandoned until it returns (it may call the Client again). At most
	// 16 calls run at once, those abandoned included: a refusal beyond
	// them is logged and not reported. A call
	// whose context has ended already, or a Client closed, reports
	// nothing and logs it. One that panics or ends its goroutine
	// (runtime.Goexit) is logged, and the refusal stands.
	Refused func(SetRefusal)
}

// SetRefusal is the fact of a Set request a [SetAllowlist] refused. The
// stage is "refused before sending": nothing reached the device.
type SetRefusal struct {
	Time time.Time
	// Dst is the device's MAC address the request was for.
	Dst ethernet.MAC
	// Block is the first block of the request the allow-list refused,
	// Qualifier its BlockQualifier.
	Block     BlockID
	Qualifier uint16
	// Err is the *NotAllowedError the call returns.
	Err error
}

// NotAllowedError is the error of a Set request a [SetAllowlist] refused:
// Block is the first block it does not allow. It matches
// profinet.ErrNotAllowed.
type NotAllowedError struct {
	Block BlockID
}

func (e *NotAllowedError) Error() string {
	return fmt.Sprintf("dcp: set %s: %v", e.Block, profinet.ErrNotAllowed)
}

// Unwrap returns profinet.ErrNotAllowed.
func (e *NotAllowedError) Unwrap() error { return profinet.ErrNotAllowed }

// setAllow is a SetAllowlist as the client keeps it: a copy taken by
// NewClient, which later changes to the application's value do not reach.
type setAllow struct {
	blocks  map[BlockID]bool
	refused func(SetRefusal)
	// running counts the calls of refused that have not returned.
	running atomic.Int32
}

func newSetAllow(a *SetAllowlist) *setAllow {
	if a == nil {
		return nil
	}
	s := &setAllow{blocks: make(map[BlockID]bool, len(a.Blocks)), refused: a.Refused}
	for _, b := range a.Blocks {
		s.blocks[b] = true
	}
	return s
}

// allows reports whether a Set may carry block b.
func (s *setAllow) allows(b BlockID) bool {
	return s == nil || b == CtrlStart || b == CtrlStop || s.blocks[b]
}

// maxRefusedRunning bounds the Refused calls of a Client running at once,
// those abandoned when their call's context ended included. The value is
// the library's choice.
const maxRefusedRunning = 16

// Allows reports whether the client's allow-list (ClientOptions.Allowed)
// lets a Set carry block b. It is true for every block without one, and
// for the transaction brackets Control/Start and Control/Stop.
func (c *Client) Allows(b BlockID) bool { return c.allow.allows(b) }

// permitted checks the blocks of a Set to dst against the allow-list. A
// refusal is logged and reported as a SetRefusal, and returned.
func (c *Client) permitted(ctx context.Context, dst ethernet.MAC, blocks []SetBlock) error {
	if c.allow == nil {
		return nil
	}
	for _, b := range blocks {
		if c.allow.allows(b.ID) {
			continue
		}
		err := &NotAllowedError{Block: b.ID}
		logx.Log(ctx, c.log, logx.Warn, "dcp: set not allowed", "dst", dst, "block", b.ID)
		if f := c.allow.refused; f != nil {
			r := SetRefusal{Time: time.Now(), Dst: dst, Block: b.ID, Qualifier: b.Qualifier, Err: err}
			// On a goroutine of its own, for as long as the caller's
			// context and the Client let the call wait; at most
			// maxRefusedRunning at once, so that calls abandoned one
			// after the other do not pile up.
			if c.allow.running.Add(1) > maxRefusedRunning {
				c.allow.running.Add(-1)
				logx.Log(ctx, c.log, logx.Warn, "dcp: SetAllowlist.Refused not called: earlier calls still run", "running", maxRefusedRunning)
				return err
			}
			gerr := c.exec.Call(ctx.Done(), func() {
				defer c.allow.running.Add(-1)
				f(r)
			})
			if errors.Is(gerr, guard.ErrStopped) {
				// It did not start.
				c.allow.running.Add(-1)
			}
			if gerr != nil {
				logx.Log(ctx, c.log, logx.Warn, "dcp: SetAllowlist.Refused failed", "error", gerr)
			}
		}
		return err
	}
	return nil
}
