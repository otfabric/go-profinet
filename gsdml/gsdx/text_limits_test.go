// SPDX-License-Identifier: MIT

package gsdx

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/otfabric/go-profinet"
)

// TestIssueTextBounded: an issue quotes at most maxIssueText octets of a
// text of the package, wherever the text comes from.
func TestIssueTextBounded(t *testing.T) {
	const parts = 300
	long := "text/" + strings.Repeat("x", 100_000)
	ents := []ent{{name: ContentTypesName, data: contentTypes(map[string]string{"xml": "application/xml", "rels": long}), method: 1}, {name: "a.xml"}}
	for i := range parts {
		name := fmt.Sprintf("p%d.xml", i)
		ents = append(ents, ent{name: name}, ent{name: "_rels/" + name + ".rels", data: rels([]string{"r", "urn:t", name})})
	}
	p := mustOpen(t, ents...)
	if len(p.Issues) < parts {
		t.Fatalf("%d issues", len(p.Issues))
	}
	for _, is := range p.Issues {
		if n := len(is.Part) + len(is.Message); n > 4*maxIssueText {
			t.Fatalf("an issue of %d octets: %.100s", n, is.Message)
		}
	}
	for n, want := range map[int]int{maxIssueText: maxIssueText, maxIssueText + 1: maxIssueText + len("...")} {
		if got := clip(strings.Repeat("x", n)); len(got) != want {
			t.Errorf("a text of %d octets has %d in an issue", n, len(got))
		}
	}
}

// TestResolvedTargetsShare: relationships to one part share its name, and
// the names of targets that do not exist are bounded together.
func TestResolvedTargetsShare(t *testing.T) {
	dir := strings.Repeat("d", 30_000)
	target := func(name string, n int) []byte {
		var rs [][]string
		for i := range n {
			rs = append(rs, []string{fmt.Sprintf("r%d", i), "urn:t", name})
		}
		return rels(rs...)
	}
	const n = maxResolvedOctets/30_000 + 10
	p := mustOpen(t, minimal(
		ent{name: dir + "/x.xml"},
		ent{name: dir + "/_rels/x.xml.rels", data: target("x.xml", n)},
	)...)
	x, ok := p.Part("/" + dir + "/x.xml")
	if !ok || len(x.Relationships) != n {
		t.Fatal("no part")
	}
	for _, r := range x.Relationships {
		if r.ResolvedTarget != x.Name || unsafe.StringData(r.ResolvedTarget) != unsafe.StringData(x.Name) {
			t.Fatal("a relationship has a copy of the part's name")
		}
	}

	p = mustOpen(t, minimal(
		ent{name: dir + "/x.xml"},
		ent{name: dir + "/_rels/x.xml.rels", data: target("gone", n)},
	)...)
	x, _ = p.Part("/" + dir + "/x.xml")
	held, unresolved := 0, 0
	for _, r := range x.Relationships {
		held += len(r.ResolvedTarget)
		if r.ResolvedTarget == "" {
			unresolved++
		}
	}
	if held > maxResolvedOctets || unresolved == 0 || unresolved > 20 {
		t.Errorf("%d octets of resolved targets, %d not resolved", held, unresolved)
	}
	if !hasIssue(p, "", "target not resolved") {
		t.Error("no issue for a target that was not resolved")
	}
}

// TestDefaultPackageLimits: Open without options applies the limits the
// package documents, and a limit is the largest value it takes.
func TestDefaultPackageLimits(t *testing.T) {
	want := Options{MaxParts: DefaultMaxParts, MaxPartSize: DefaultMaxPartSize, MaxTotalSize: DefaultMaxTotalSize, MaxRatio: DefaultMaxRatio}
	if got := (Options{}).withDefaults(); got != want {
		t.Errorf("defaults %+v, want %+v", got, want)
	}
	const size = 1000
	ents := minimal(ent{name: "big.bin", data: make([]byte, size), method: 1})
	total := 0
	for _, e := range ents {
		total += len(e.data)
	}
	b := zipOf(t, ents...)
	for name, tc := range map[string]struct{ at, over Options }{
		"part":  {Options{MaxPartSize: size}, Options{MaxPartSize: size - 1}},
		"total": {Options{MaxTotalSize: int64(total)}, Options{MaxTotalSize: int64(total) - 1}},
		"parts": {Options{MaxParts: len(ents)}, Options{MaxParts: len(ents) - 1}},
	} {
		if _, err := Open(bytes.NewReader(b), int64(len(b)), tc.at); err != nil {
			t.Errorf("%s at the limit: %v", name, err)
		}
		if _, err := Open(bytes.NewReader(b), int64(len(b)), tc.over); !errors.Is(err, profinet.ErrResourceExhausted) {
			t.Errorf("%s over the limit: %v", name, err)
		}
	}
}
