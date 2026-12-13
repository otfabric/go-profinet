// SPDX-License-Identifier: MIT

package bridge

import (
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

// TestBlockedLoggerDoesNotStopTheBridge (C1 for the Logger): while the
// Logger blocks on the report of a port state change, SetState returns,
// the next one too, the bridge forwards, and Close returns within its
// second, the Logger abandoned.
func TestBlockedLoggerDoesNotStopTheBridge(t *testing.T) {
	lg := &holdLogger{entered: make(chan struct{}), gate: make(chan struct{})}
	defer close(lg.gate)
	e := newEnv(t, 2, Config{Logger: lg})
	setState := func(s State) {
		t.Helper()
		done := make(chan struct{})
		go func() { e.b.SetState(1, s); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("SetState(%s) waits for the Logger", s)
		}
	}
	setState(Blocked)
	select {
	case <-lg.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing logged")
	}
	setState(Forwarding)
	send(t, e.hosts[0], frame(hostB, hostA, 1))
	if recv(e.hosts[1], 1, wait) == nil {
		t.Fatal("not forwarded while the Logger blocks")
	}
	done := make(chan struct{})
	start := time.Now()
	go func() { _ = e.b.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for the Logger")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Close took %s", took)
	}
}
