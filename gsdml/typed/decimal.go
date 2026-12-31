// SPDX-License-Identifier: MIT

package typed

import "strings"

// decimal is an xsd:decimal (or integer) value: its sign and its digits
// without leading and trailing zeros. Comparing digits keeps the work in
// proportion to the text, which a conversion to a binary number does not.
type decimal struct {
	neg       bool
	int, frac string
}

// parseDecimal reads the lexical form of an xsd:decimal. It has no
// exponent, as the type has none.
func parseDecimal(s string) (decimal, bool) {
	var d decimal
	if s != "" && (s[0] == '+' || s[0] == '-') {
		d.neg = s[0] == '-'
		s = s[1:]
	}
	i, f, _ := strings.Cut(s, ".")
	if i == "" && f == "" || !digits(i) || !digits(f) {
		return decimal{}, false
	}
	d.int, d.frac = strings.TrimLeft(i, "0"), strings.TrimRight(f, "0")
	if d.int == "" && d.frac == "" {
		d.neg = false
	}
	return d, true
}

func digits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// cmp compares two values: -1, 0 or 1.
func (d decimal) cmp(o decimal) int {
	if d.neg != o.neg {
		if d.neg {
			return -1
		}
		return 1
	}
	c := len(d.int) - len(o.int)
	if c == 0 {
		c = strings.Compare(d.int, o.int)
	}
	if c == 0 {
		c = strings.Compare(d.frac, o.frac)
	}
	switch {
	case c == 0:
		return 0
	case (c < 0) != d.neg:
		return -1
	}
	return 1
}

// String is the canonical form: equal values have the same.
func (d decimal) String() string {
	s := d.int
	if s == "" {
		s = "0"
	}
	if d.frac != "" {
		s += "." + d.frac
	}
	if d.neg {
		s = "-" + s
	}
	return s
}
