// SPDX-License-Identifier: MIT

package gsdml

import (
	"fmt"
	"math/big"
	"sort"
)

// maxValueChecks bounds the ValueItem values one document's Check, one
// plan or one record's Check encodes and compares. A ValueItem is worked
// through once for each kind of field that names it, so the bound is
// beyond any file of plausible content; a field past it is reported as not
// compared.
const maxValueChecks = 1 << 21

// maxHeldValues bounds the values of the sets kept for the fields to come.
const maxHeldValues = 1 << 18

// valueSets holds what is known of the ValueItems for the fields that
// name them, so that a record of many fields, or a document of many
// records, does not work through the same values for each.
type valueSets struct {
	sets map[valueSetKey]*valueSet
	held int
	left int
}

func newValueSets() *valueSets {
	return &valueSets{sets: map[valueSetKey]*valueSet{}, left: maxValueChecks}
}

// valueSetKey is a list of values and what decides whether a field can
// hold them.
type valueSetKey struct {
	first     *ParameterValue
	n         int
	dataType  DataType
	length    int
	bitLength uint8
}

// valueSet is the values of a ValueItem for one kind of field.
type valueSet struct {
	// contents are the values as text, for a string field.
	contents map[string]bool
	// numbers are the values as numbers; those the field can hold are
	// true.
	numbers map[string]bool
	// runs are the integers the field can hold, as ranges in ascending
	// order that neither meet nor overlap.
	runs []intRange
	// bad are the messages for the values the field cannot hold, at most
	// maxRecordIssues; more counts the others.
	bad  []string
	more int
}

type intRange struct{ lo, hi *big.Int }

// of returns the set of a field's values. ok is false when that is beyond
// maxValueChecks. Each value is written through the field's encoder into
// scratch, a record of the field's record, so that it is checked for the
// field's type and width as Set checks a value: 300 is no Unsigned8, -1 no
// unsigned value, 2 no Bit.
func (v *valueSets) of(f *ParameterField, ref *Ref, scratch []byte) (s *valueSet, ok bool) {
	if len(f.Values) == 0 {
		return &valueSet{}, true
	}
	k := valueSetKey{first: &f.Values[0], n: len(f.Values), dataType: f.DataType, length: f.Length, bitLength: f.BitLength}
	if s := v.sets[k]; s != nil {
		return s, true
	}
	if len(f.Values) > v.left {
		return nil, false
	}
	v.left -= len(f.Values)
	if v.held += len(f.Values); v.held > maxHeldValues {
		clear(v.sets)
		v.held = len(f.Values)
	}
	s = newValueSet(f, ref, scratch)
	v.sets[k] = s
	return s, true
}

func newValueSet(f *ParameterField, ref *Ref, scratch []byte) *valueSet {
	s := &valueSet{}
	if isStringType(f.DataType) {
		s.contents = make(map[string]bool, len(f.Values))
	} else {
		s.numbers = make(map[string]bool, len(f.Values))
	}
	var ints []*big.Int
	for _, a := range f.Values {
		err := putRef(scratch, ref, a.Content, "ValueItem value")
		if err != nil {
			if len(s.bad) < maxRecordIssues {
				s.bad = append(s.bad, fmt.Sprintf("ValueItem value %q is no value of the field: %v", clip(a.Content), err))
			} else {
				s.more++
			}
		}
		if s.contents != nil {
			s.contents[a.Content] = true
			continue
		}
		if c, ok := f.numeric(a.Content); ok {
			n := c.RatString()
			if err == nil && !s.numbers[n] {
				s.numbers[n] = true
				if c.IsInt() {
					ints = append(ints, c.Num())
				}
			} else if !s.numbers[n] {
				s.numbers[n] = false
			}
		}
	}
	sort.Slice(ints, func(i, j int) bool { return ints[i].Cmp(ints[j]) < 0 })
	one := big.NewInt(1)
	for _, n := range ints {
		if k := len(s.runs) - 1; k >= 0 && new(big.Int).Add(s.runs[k].hi, one).Cmp(n) == 0 {
			s.runs[k].hi = n
			continue
		}
		s.runs = append(s.runs, intRange{n, n})
	}
	return s
}

// assigned reports whether a value is one of the set's: compared as
// numbers for a numeric or Boolean field (a value that is no number
// matches nothing), as text for a string field.
func (s *valueSet) assigned(f *ParameterField, value string) bool {
	if isStringType(f.DataType) {
		return s.contents[value]
	}
	v, ok := f.numeric(value)
	if !ok {
		return false
	}
	_, ok = s.numbers[v.RatString()]
	return ok
}

// subset reports whether every value of the ranges of an AllowedValues is
// one of the set's that the field can hold.
func (s *valueSet) subset(f *ParameterField, ranges []valueRange) bool {
	for _, r := range ranges {
		if !s.hasRange(f, r) {
			return false
		}
	}
	return true
}

// hasRange reports whether every value of an AllowedValues range is in the
// set: for an integer field each integer from lo to hi, for a float field
// a single value.
func (s *valueSet) hasRange(f *ParameterField, r valueRange) bool {
	if f.DataType == DataTypeFloat32 || f.DataType == DataTypeFloat64 {
		return r.lo.Cmp(r.hi) == 0 && s.numbers[r.lo.RatString()]
	}
	// The integers from ceil(lo) to floor(hi); big.Int.Div rounds toward
	// minus infinity for a positive divisor, and a Rat's is positive.
	lo := new(big.Int).Div(r.lo.Num(), r.lo.Denom())
	if !r.lo.IsInt() {
		lo.Add(lo, big.NewInt(1))
	}
	hi := new(big.Int).Div(r.hi.Num(), r.hi.Denom())
	if lo.Cmp(hi) > 0 {
		return true // an empty range
	}
	i := sort.Search(len(s.runs), func(i int) bool { return s.runs[i].hi.Cmp(lo) >= 0 })
	return i < len(s.runs) && s.runs[i].lo.Cmp(lo) <= 0 && s.runs[i].hi.Cmp(hi) >= 0
}
