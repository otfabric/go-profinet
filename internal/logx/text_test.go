// SPDX-License-Identifier: MIT

package logx

import (
	"strings"
	"testing"
)

// TestTextOfAPeer: what a peer sent does not end the line or carry control
// characters.
func TestTextOfAPeer(t *testing.T) {
	for in, want := range map[string]string{
		"plc-1":           "m k=plc-1",
		"pumpe süd 1":     "m k=pumpe süd 1",
		"plc\nWARN other": `m k="plc\nWARN other"`,
		"a\x1b[2J":        `m k="a\x1b[2J"`,
		"a\u009b2J":       `m k="a\u009b2J"`,
		"a\xff":           `m k="a\xff"`,
		"":                "m k=",
	} {
		if got := (entry{"m", []any{"k", in}}).String(); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
	if got := (entry{"m", []any{"odd\n"}}).String(); strings.Contains(got, "\n") {
		t.Errorf("%q", got)
	}
}
