// SPDX-License-Identifier: MIT

package typed

import (
	"encoding/xml"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	profinet "github.com/otfabric/go-profinet"
)

// allocates returns the fewest octets fn allocates in three runs.
func allocates(fn func()) uint64 {
	least := ^uint64(0)
	for range 3 {
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		fn()
		runtime.ReadMemStats(&m1)
		least = min(least, m1.TotalAlloc-m0.TotalAlloc)
	}
	return least
}

// within fails t when fn takes more than factor times as long as base: the
// shortest of three runs of each, in turns. When all is well both take
// about as long, so that a busy or throttled processor slows both alike.
func within(t *testing.T, factor int, base, fn func()) {
	t.Helper()
	took := func(f func()) time.Duration {
		start := time.Now()
		f()
		return time.Since(start)
	}
	b, d := took(base), took(fn)
	for range 2 {
		b, d = min(b, took(base)), min(d, took(fn))
	}
	if d > time.Duration(factor)*b {
		t.Errorf("took %s, more than %d times the %s to compare with", d, factor, b)
	}
}

func parsed(t *testing.T, s string) *Node {
	t.Helper()
	n, err := ParseNode([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestParseNodeWork: what ParseNode allocates and how long it takes
// follow the size of the document, whatever it is made of.
func TestParseNodeWork(t *testing.T) {
	const n = 1000
	var prefixes strings.Builder
	for i := range n {
		fmt.Fprintf(&prefixes, ` xmlns:p%d="u"`, i)
	}
	for name, doc := range map[string]string{
		"text in pieces":        "<a>" + strings.Repeat("0123456789<!---->", 10*n) + "</a>",
		"declarations repeated": "<a" + prefixes.String() + ">" + strings.Repeat(`<b xmlns:q="u"/>`, n) + "</a>",
	} {
		if got, limit := allocates(func() { parsed(t, doc) }), uint64(100*len(doc)); got > limit {
			t.Errorf("%s: %d octets for a document of %d, limit %d", name, got, len(doc), limit)
		}
	}
	// One element with sixteen times the attributes of sixteen others: about
	// the same work, and sixteen times as much when each attribute is
	// compared with all others.
	attributes := func(times, n int) func() {
		var b strings.Builder
		b.WriteString("<a")
		for i := range n {
			fmt.Fprintf(&b, ` a%d=""`, i)
		}
		b.WriteString("/>")
		return func() {
			for range times {
				if got := len(parsed(t, b.String()).Attrs); got != n {
					t.Errorf("%d attributes", got)
				}
			}
		}
	}
	within(t, 8, attributes(16, 5000), attributes(1, 80000))
}

// TestParseNodeText: comments and processing instructions do not split
// character data, elements do.
func TestParseNodeText(t *testing.T) {
	n := parsed(t, "<a>x<!-- c -->y<?p i?><![CDATA[<z>]]><b>1</b>2<c/></a>")
	var got []string
	for _, c := range n.Children {
		got = append(got, c.Name.Local+"="+c.Text)
	}
	if s := strings.Join(got, "|"); s != "=xy<z>|b=|=2|c=" {
		t.Fatalf("children %s", s)
	}
	if s := n.Children[1].CharData(); s != "1" {
		t.Fatalf("b %q", s)
	}
}

// TestParseNodeManyAttributes: the rules for attributes are the same
// below and above manyAttrs.
func TestParseNodeManyAttributes(t *testing.T) {
	for _, n := range []int{2, manyAttrs, 3 * manyAttrs} {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, ` p:a%d="%d"`, i, i)
		}
		doc := func(more string) string { return `<r xmlns:p="u" xmlns:q="u"><e` + b.String() + more + `/></r>` }
		e := parsed(t, doc("")).Children[0]
		if v, ok := e.Attr("u", fmt.Sprintf("a%d", n-1)); !ok || v != fmt.Sprint(n-1) || len(e.Attrs) != n {
			t.Errorf("%d attributes: %q %v", n, v, ok)
		}
		for _, bad := range []string{` q:a0=""`, ` x:b=""`} {
			if _, err := ParseNode([]byte(doc(bad))); !errors.Is(err, profinet.ErrMalformed) {
				t.Errorf("%d attributes and %s: %v", n, bad, err)
			}
		}
	}
}

// TestNamespaceNameLimit: a namespace name of maxNamespaceName octets is
// read, a longer one refused, and so Marshal of what was read is bounded.
func TestNamespaceNameLimit(t *testing.T) {
	doc := func(n int) string {
		return `<a xmlns:p="` + strings.Repeat("u", n) + `">` + strings.Repeat("<p:b/>", 1000) + `</a>`
	}
	n := parsed(t, doc(maxNamespaceName))
	if got := len(n.Marshal()); got > 1000*(maxNamespaceName+100) {
		t.Errorf("Marshal wrote %d octets", got)
	}
	if _, err := ParseNode([]byte(doc(maxNamespaceName + 1))); !errors.Is(err, profinet.ErrResourceExhausted) {
		t.Errorf("a longer name: %v", err)
	}
}

// TestManyLikeElements: a field of more than 65 535 elements decodes, and
// keeps their order.
func TestManyLikeElements(t *testing.T) {
	const n = 1<<16 + 5
	rec := &Node{Name: xml.Name{Space: nsDeviceProfile, Local: "ParameterRecordDataItem"}}
	for range n {
		rec.Children = append(rec.Children, &Node{Name: xml.Name{Space: nsDeviceProfile, Local: "Const"}})
	}
	b := &builder{}
	v := new(ParameterRecordDataT_V244).from(rec, b)
	if b.err != nil || v == nil || len(v.Const) != n {
		t.Fatalf("%v", b.err)
	}
	if !validOrder(v.order, []int{0, n, 0, 0}) {
		t.Fatalf("order of %d", len(v.order))
	}
	if p := v.order[n-1]; p.i != n-1 {
		t.Fatalf("last position %v", p)
	}
}

// TestNumberLimits: the time for a number is in proportion to its digits,
// and what is kept of it to its text.
func TestNumberLimits(t *testing.T) {
	// The range takes no longer to check than the digits do.
	long := strings.Repeat("1", 2<<20)
	within(t, 8, func() {
		if err := checkInteger(bInteger, long); err != nil {
			t.Error("an integer without bounds was refused")
		}
	}, func() {
		if err := checkInteger(bUnsignedShort, long); err == nil {
			t.Error("accepted")
		}
	})
	for _, n := range []int{maxDigits, maxDigits + 1} {
		_, err := parseLexical[Integer](strings.Repeat("1", n))
		if errors.Is(err, profinet.ErrResourceExhausted) != (n > maxDigits) || err != nil && n <= maxDigits {
			t.Errorf("%d digits: %v", n, err)
		}
	}
	v := &validator{sc: &schemaTables{simples: []simpleSpec{{variety: vAtomic, builtin: bUnsignedShort, ws: wsCollapse}}}}
	const num = 0
	if got := v.canonical(num, "1e1000000"); len(got) > 64 {
		t.Errorf("a key of %d octets", len(got))
	}
	for in, want := range map[string]string{"+007": "d7", "-0": "d0", "10.50": "d10.5", " 3 ": "d3"} {
		if got := v.canonical(num, in); got != want {
			t.Errorf("canonical %q = %q, want %q", in, got, want)
		}
	}
}

func TestDecimal(t *testing.T) {
	order := []string{"-100", "-20.5", "-20.49", "-0.1", "0", "0.09", "0.1", "0.11", "1", "9", "10", "10.000001", "99"}
	for i, a := range order {
		for j, b := range order {
			x, ok := parseDecimal(a)
			y, ok2 := parseDecimal(b)
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got := x.cmp(y); !ok || !ok2 || got != want {
				t.Errorf("%s cmp %s = %d", a, b, got)
			}
		}
	}
	for in, want := range map[string]string{"-00.00": "0", "+01.10": "1.1", ".5": "0.5", "5.": "5", "-.50": "-0.5"} {
		if d, ok := parseDecimal(in); !ok || d.String() != want {
			t.Errorf("%q = %s %v, want %s", in, d, ok, want)
		}
	}
	for _, bad := range []string{"", "+", ".", "1e3", "1/2", "0x1", "1.2.3", "--1", " 1"} {
		if _, ok := parseDecimal(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestKeyTables: a keyref looks at the tables of its element and its
// descendants only, whatever number came before.
func TestKeyTables(t *testing.T) {
	v := &validator{tables: map[int32][]keyTable{}}
	add := func(pre int, keys ...string) {
		k := keyTable{pre: pre, tuple: map[string]bool{}}
		for _, s := range keys {
			k.tuple[s] = true
		}
		v.tables[0] = append(v.tables[0], k)
	}
	for i := range 1000 {
		add(i, "before")
	}
	at := &nodeInfo{pre: 1000, end: 2000}
	if got := v.keyTables(0, at); len(got) != 0 {
		t.Fatalf("%d tables of other elements", len(got))
	}
	for i := range maxKeyTables + 1 {
		add(1000+i, fmt.Sprint("k", i))
		got := v.keyTables(0, at)
		if want := min(i+1, maxKeyTables); len(got) != want && (i < maxKeyTables || len(got) != 1) {
			t.Fatalf("%d tables for %d", len(got), i+1)
		}
		for j := range i + 1 {
			if !inKeyTables(got, fmt.Sprint("k", j)) {
				t.Fatalf("k%d of %d not found", j, i+1)
			}
		}
		if inKeyTables(got, "before") || inKeyTables(got, "other") {
			t.Fatal("a key of another element")
		}
	}
}

// TestDecodeNumberLimit: the limit on the digits keeps its identity through
// Decode.
func TestDecodeNumberLimit(t *testing.T) {
	n := &Node{Name: xml.Name{Local: "x"}}
	_, err := parseLexical[Integer](strings.Repeat("1", maxDigits+1))
	for _, err := range []error{valueError(n, err), attrError(n, xml.Attr{}, err)} {
		if !errors.Is(err, profinet.ErrResourceExhausted) || !errors.Is(err, profinet.ErrMalformed) {
			t.Errorf("%v", err)
		}
	}
	if err := unknownElement(n, n); errors.Is(err, profinet.ErrResourceExhausted) || !errors.Is(err, profinet.ErrMalformed) {
		t.Errorf("%v", err)
	}
}

// TestPrefixScopes: a declaration holds for its element and what is in it,
// and gives the outer one back at the end tag.
func TestPrefixScopes(t *testing.T) {
	n := parsed(t, `<p:a xmlns:p="1" xmlns="d"><p:b xmlns:p="2" p:x=""><p:c/><e xmlns=""/></p:b><p:f p:x=""/><g/></p:a>`)
	b := n.Children[0]
	got := []string{n.Name.Space, b.Name.Space, b.Attrs[0].Name.Space, b.Children[0].Name.Space, b.Children[1].Name.Space,
		n.Children[1].Name.Space, n.Children[1].Attrs[0].Name.Space, n.Children[2].Name.Space}
	if s := strings.Join(got, ","); s != "1,2,2,2,,1,1,d" {
		t.Errorf("namespaces %s", s)
	}
	for _, bad := range []string{`<a><b xmlns:p="1"/><p:c/></a>`, `<a><b xmlns:p="1"/><c p:x=""/></a>`} {
		if _, err := ParseNode([]byte(bad)); !errors.Is(err, profinet.ErrMalformed) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// TestPrefixLookupDepth: resolving a prefix does not cost the depth of the
// element.
func TestPrefixLookupDepth(t *testing.T) {
	doc := func(depth int) []byte {
		var b strings.Builder
		b.WriteString(`<a xmlns:p="u">`)
		for i := range depth {
			fmt.Fprintf(&b, `<b xmlns:q%d="u">`, i)
		}
		var e strings.Builder
		e.WriteString("<c")
		for i := range manyAttrs - 1 {
			fmt.Fprintf(&e, ` p:a%d=""`, i)
		}
		b.WriteString(strings.Repeat(e.String()+"/>", 20000) + strings.Repeat("</b>", depth) + "</a>")
		return []byte(b.String())
	}
	took := func(d []byte) time.Duration {
		least := time.Hour
		for range 3 {
			start := time.Now()
			if _, err := ParseNode(d); err != nil {
				t.Fatal(err)
			}
			least = min(least, time.Since(start))
		}
		return least
	}
	if flat, deep := took(doc(1)), took(doc(MaxDepth-3)); deep > 4*flat {
		t.Errorf("%s at depth %d, %s at the top", deep, MaxDepth-3, flat)
	}
}
