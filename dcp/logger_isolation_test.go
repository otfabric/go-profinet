// SPDX-License-Identifier: MIT

package dcp

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-profinet/ethernet"
)

// holdLogger blocks every call until the test releases it.
type holdLogger struct {
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func (l *holdLogger) hold()                 { l.once.Do(func() { close(l.entered) }); <-l.gate }
func (l *holdLogger) Debugf(string, ...any) { l.hold() }
func (l *holdLogger) Infof(string, ...any)  { l.hold() }
func (l *holdLogger) Warnf(string, ...any)  { l.hold() }
func (l *holdLogger) Errorf(string, ...any) { l.hold() }

// TestResponderLoggerDoesNotStopIdentify: while the Logger blocks on the
// report of a malformed frame, the responder answers Identify.
func TestResponderLoggerDoesNotStopIdentify(t *testing.T) {
	lg := &holdLogger{entered: make(chan struct{}), gate: make(chan struct{})}
	defer close(lg.gate)
	_, raw, _ := responderEnv(t, testStation(), ResponderOptions{NoResponseDelay: true, Logger: lg}, devMAC, 0)
	raw.sendPayload(t, devMAC, []byte{0xFE, 0xFE, 0x05, 0x00, 0, 0, 0, 1, 0, 0, 0xFF, 0xFF})
	select {
	case <-lg.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("not logged")
	}
	raw.send(t, ethernet.DCPIdentifyMulticast, &Frame{FrameID: FrameIDIdentifyRequest, Service: ServiceIdentify, Type: TypeRequest, Xid: 1, ResponseDelay: 1, Blocks: FilterAll()})
	if _, f, ok := raw.recv(t, 2*time.Second); !ok || f.FrameID != FrameIDIdentifyResponse {
		t.Fatal("Identify not answered while the Logger blocks")
	}
}

// TestClientLoggerDoesNotStopTheClient (C1 for the client's Logger):
// while the Logger blocks on the report of a malformed frame, the
// client's receiving goroutine goes on: a Get is answered, and Close
// returns within its second, the Logger abandoned.
func TestClientLoggerDoesNotStopTheClient(t *testing.T) {
	lg := &holdLogger{entered: make(chan struct{}), gate: make(chan struct{})}
	defer close(lg.gate)
	_, c, raw := newClientEnv(t, ClientOptions{Timeout: time.Second, Retries: -1, Logger: lg})
	fakeDevice(t, raw, func(req Frame) []*Frame {
		return []*Frame{{FrameID: FrameIDGetSet, Service: req.Service, Type: TypeResponseSuccess, Xid: req.Xid,
			Blocks: []Block{{ID: DeviceName, HasInfo: true, Data: []byte("dut")}}}}
	})
	raw.sendPayload(t, clientMAC, []byte{0xFE, 0xFE, 0x05, 0x00, 0, 0, 0, 1, 0, 0, 0xFF, 0xFF})
	select {
	case <-lg.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("not logged")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Get(ctx, rawMAC, DeviceName); err != nil {
		t.Fatalf("Get while the Logger blocks: %v", err)
	}
	done := make(chan struct{})
	start := time.Now()
	go func() { _ = c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for the Logger")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Close took %s", took)
	}
}
