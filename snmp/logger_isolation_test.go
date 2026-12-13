// SPDX-License-Identifier: MIT

package snmp

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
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

// TestBlockedLoggerDoesNotStopServe (C1 for the Logger): while the Logger
// blocks on the report of a malformed message, Serve answers the next
// request, and Close returns within its second, the Logger abandoned.
func TestBlockedLoggerDoesNotStopServe(t *testing.T) {
	lg := &holdLogger{entered: make(chan struct{}), gate: make(chan struct{})}
	defer close(lg.gate)
	conn := udpConn(t)
	var a *Agent
	a, err := NewAgent(conn, true, Config{Community: "public", MIB: testMIB(t, func() Stats { return a.Stats() }), Logger: lg})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- a.Serve(context.Background()) }()
	cl := udpConn(t)
	send := func(b []byte) {
		if _, err := cl.WriteTo(b, conn.LocalAddr()); err != nil {
			t.Fatal(err)
		}
	}
	send([]byte{0x30, 0x03, 0x02, 0x01})
	select {
	case <-lg.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing logged")
	}
	m := req(Version2c, PDUGetRequest, oidSysName)
	m.Community = []byte("public")
	b, _ := m.AppendTo(nil)
	send(b)
	_ = cl.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 2000)
	n, _, err := cl.ReadFrom(buf)
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		t.Fatal("no answer while the Logger blocks")
	} else if err != nil {
		t.Fatal(err)
	}
	if r, err := Decode(buf[:n]); err != nil || string(r.PDU.VarBinds[0].Value.Bytes) != "dut" {
		t.Fatalf("answer %+v, %v", r, err)
	}
	done := make(chan struct{})
	start := time.Now()
	go func() { _ = a.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for the Logger")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Close took %s", took)
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve: %v", err)
	}
}
