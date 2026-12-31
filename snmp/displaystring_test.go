// SPDX-License-Identifier: MIT

package snmp

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestDisplayStringCut: a long text is cut to 255 octets at a character
// boundary, before the first octet that is no UTF-8.
func TestDisplayStringCut(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{strings.Repeat("a", 255), 255},
		{strings.Repeat("a", 256), 255},
		{strings.Repeat("a", 254) + "é", 254},
		{strings.Repeat("a", 253) + "éx", 255},
		{strings.Repeat("a", 253) + "€", 253},
		{"\xff" + strings.Repeat("a", 300), 0},
		{"ab\xe2\x82" + strings.Repeat("a", 300), 2},
		{strings.Repeat("a", 100) + "\uFFFD" + strings.Repeat("a", 300), 255},
	} {
		got := string(displayString(tc.in).Bytes)
		if len(got) != tc.want || !strings.HasPrefix(tc.in, got) || !utf8.ValidString(got) {
			t.Errorf("%.10q of %d octets: cut to %d, want %d", tc.in, len(tc.in), len(got), tc.want)
		}
	}
}
