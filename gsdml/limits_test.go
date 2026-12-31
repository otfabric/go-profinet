// SPDX-License-Identifier: MIT

package gsdml

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/model"
)

// limitDoc is a document of one device access point: its attributes and
// module references, the module list, the submodule list and the value
// list.
type limitDoc struct {
	dapAttrs, dapRefs, dapSubs      string
	daps                            int
	modules, submodules, valueLists string
}

func (l limitDoc) parse(t *testing.T) (*Document, int) {
	t.Helper()
	var b strings.Builder
	b.WriteString(docHead + `<ProfileBody><DeviceIdentity VendorID="0x1" DeviceID="0x2"/><ApplicationProcess><DeviceAccessPointList>`)
	for i := range max(l.daps, 1) {
		fmt.Fprintf(&b, `<DeviceAccessPointItem ID="D%d" ModuleIdentNumber="0x99" PhysicalSlots="0..32767" %s>`, i, l.dapAttrs)
		b.WriteString(`<UseableModules>` + l.dapRefs + `</UseableModules>` + l.dapSubs)
		b.WriteString(`<VirtualSubmoduleList><VirtualSubmoduleItem ID="V" SubmoduleIdentNumber="0x1"/></VirtualSubmoduleList></DeviceAccessPointItem>`)
	}
	b.WriteString(`</DeviceAccessPointList><ModuleList>` + l.modules + `</ModuleList><SubmoduleList>` + l.submodules + `</SubmoduleList><ValueList>` + l.valueLists + `</ValueList></ApplicationProcess></ProfileBody></ISO15745Profile>`)
	return mustParse(t, []byte(b.String())), b.Len()
}

// moduleXML is a module with one virtual submodule, its records and its
// configurable submodules.
func moduleXML(id string, ident int, records, refs string) string {
	return fmt.Sprintf(`<ModuleItem ID="%s" ModuleIdentNumber="0x%x"><VirtualSubmoduleList><VirtualSubmoduleItem ID="S" SubmoduleIdentNumber="0x2"><RecordDataList>%s</RecordDataList></VirtualSubmoduleItem></VirtualSubmoduleList><UseableSubmodules>%s</UseableSubmodules></ModuleItem>`, id, ident, records, refs)
}

const bigRecord = `<ParameterRecordDataItem Index="1" Length="65535"/>`

// held returns the octets that stay in use for what fn returns.
func held[T any](t *testing.T, fn func() T) uint64 {
	t.Helper()
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	v := fn()
	runtime.GC()
	runtime.ReadMemStats(&m1)
	runtime.KeepAlive(v)
	if m1.HeapAlloc < m0.HeapAlloc {
		return 0
	}
	return m1.HeapAlloc - m0.HeapAlloc
}

func must[T any](t *testing.T) func(v T, err error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// TestReferencesShareAModule: a module or a submodule with a large record
// is converted once and held once, however many references name it.
func TestReferencesShareAModule(t *testing.T) {
	const refs = 200
	var allowed, spaced, subs strings.Builder
	for i := range refs {
		allowed.WriteString(`<ModuleItemRef ModuleItemTarget="M" AllowedInSlots="1..100"/>`)
		fmt.Fprintf(&spaced, `<ModuleItemRef ModuleItemTarget="M%s" AllowedInSlots="1..100"/>`, strings.Repeat(" ", i))
		subs.WriteString(`<SubmoduleItemRef SubmoduleItemTarget="C" AllowedInSubslots="2..100"/>`)
	}
	sub := `<SubmoduleItem ID="C" SubmoduleIdentNumber="0x3"><RecordDataList>` + bigRecord + `</RecordDataList></SubmoduleItem>`
	const limit = 3 << 20 // the references alone would be 200 records of 64 KiB, 12.5 MiB
	for name, l := range map[string]limitDoc{
		"one target":          {dapRefs: allowed.String(), modules: moduleXML("M", 5, bigRecord, "")},
		"targets with spaces": {dapRefs: spaced.String(), modules: moduleXML("M", 5, bigRecord, "")},
		"submodules":          {dapRefs: `<ModuleItemRef ModuleItemTarget="M" AllowedInSlots="1..100"/>`, modules: moduleXML("M", 5, "", subs.String()), submodules: sub},
	} {
		t.Run(name, func(t *testing.T) {
			doc, _ := l.parse(t)
			if n := held(t, func() *model.Device { return must[*model.Device](t)(ToModel(doc, "")) }); n > limit {
				t.Errorf("ToModel holds %d octets", n)
			}
			cfg := must[*Configuration](t)(NewConfiguration(doc, ""))
			if n := held(t, func() *Configuration { return must[*Configuration](t)(NewConfiguration(doc, "")) }); n > limit {
				t.Errorf("NewConfiguration holds %d octets", n)
			}
			if n := held(t, func() *model.Device { return must[*model.Device](t)(cfg.Resolve()) }); n > limit {
				t.Errorf("Resolve holds %d octets", n)
			}
			if n := held(t, cfg.Modules); n > limit {
				t.Errorf("Modules holds %d octets", n)
			}
			// What the caller does with a result does not reach the
			// configuration.
			a := cfg.Modules()
			for _, m := range a {
				for _, s := range append(append([]model.Submodule{}, m.Module.Submodules...), optionSubmodules(m.Submodules)...) {
					for _, r := range s.Records {
						r.Default[0] = 0xEE
					}
				}
			}
			for _, m := range cfg.Modules() {
				for _, s := range append(append([]model.Submodule{}, m.Module.Submodules...), optionSubmodules(m.Submodules)...) {
					for _, r := range s.Records {
						if r.Default[0] != 0 {
							t.Fatal("the configuration changed")
						}
					}
				}
			}
		})
	}
}

func optionSubmodules(os []SubmoduleOption) []model.Submodule {
	var out []model.Submodule
	for _, o := range os {
		out = append(out, o.Submodule)
	}
	return out
}

// TestAnalyzeModelsShares: the reports of many device access points hold
// a module they share once, and what they hold together is bounded.
func TestAnalyzeModelsShares(t *testing.T) {
	doc, _ := limitDoc{daps: 200, dapRefs: `<ModuleItemRef ModuleItemTarget="M" AllowedInSlots="1..100"/>`, modules: moduleXML("M", 5, bigRecord, "")}.parse(t)
	if n := held(t, func() []ModelReport { return must[[]ModelReport](t)(AnalyzeModels(doc)) }); n > 3<<20 {
		t.Errorf("AnalyzeModels holds %d octets", n)
	}

	// 200 modules of 64 KiB are 12.5 MiB. Counted again for each of the
	// eight access points they would exceed maxAnalyzedOctets.
	var refs, mods strings.Builder
	for i := range 200 {
		fmt.Fprintf(&refs, `<ModuleItemRef ModuleItemTarget="M%d" AllowedInSlots="1..100"/>`, i)
		mods.WriteString(moduleXML(fmt.Sprintf("M%d", i), 10+i, bigRecord, ""))
	}
	doc, _ = limitDoc{daps: 8, dapRefs: refs.String(), modules: mods.String()}.parse(t)
	reps := must[[]ModelReport](t)(AnalyzeModels(doc))
	for _, r := range reps {
		if r.Outcome != OutcomeConverted {
			t.Fatalf("DAP %s: %s %s", r.DAP, r.Outcome, r.Error)
		}
	}
}

// TestAnalyzeModelsLimit: beyond maxAnalyzedOctets a module and a DAP are
// reported as resource_exhausted, and nothing more is converted; what came
// before keeps its report.
func TestAnalyzeModelsLimit(t *testing.T) {
	doc, _ := limitDoc{daps: 3, dapRefs: `<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1..100"/>`, modules: moduleXML("M", 5, `<ParameterRecordDataItem Index="1" Length="10"/>`, `<SubmoduleItemRef SubmoduleItemTarget="C" AllowedInSubslots="2"/>`)}.parse(t)
	ap := doc.ProfileBody.ApplicationProcess
	mi := ap.ModuleList.ModuleItems[0]
	a := newAnalysis(doc)
	a.held = maxAnalyzedOctets - 10 - recordHeld
	if _, err := a.module(mi); err != nil {
		t.Fatalf("a module that fits: %v", err)
	}
	if _, _, err := a.model("D0"); !errors.Is(err, profinet.ErrResourceExhausted) {
		t.Fatalf("a model beyond the limit: %v", err)
	}
	if m, dapErr, err := a.model("D1"); m != nil || dapErr != nil || !errors.Is(err, profinet.ErrResourceExhausted) {
		t.Fatalf("the next model: %v %v", dapErr, err)
	}
	// Nothing is converted for a module that comes after.
	if m, err := a.module(&ModuleItem{ID: "N"}); !errors.Is(err, profinet.ErrResourceExhausted) || m == nil {
		t.Fatalf("the next module: %v", err)
	}
	b := newAnalysis(doc)
	b.held = maxAnalyzedOctets - 9 - recordHeld
	m, err := b.module(mi)
	if !errors.Is(err, profinet.ErrResourceExhausted) || m.octets != 0 || len(m.mod.Submodules) != 0 {
		t.Fatalf("a module beyond the limit: %v, kept %+v", err, m)
	}
	if refs := b.submoduleRefs(&UseableSubmodules{SubmoduleItemRefs: []*SubmoduleItemRef{{SubmoduleItemTarget: "C", UsedInSubslots: "2..9"}, {SubmoduleItemTarget: "D", AllowedInSubslots: "2"}}}, "p"); refs[0].Outcome != OutcomeResourceExhausted || refs[0].ConfiguredSubslots != nil || refs[1].Outcome != OutcomeOmitted {
		t.Fatalf("submodule references %+v", refs)
	}
}

// TestCheckRecordsHeld: Check does not hold the octets of the records it
// has checked.
func TestCheckRecordsHeld(t *testing.T) {
	var recs strings.Builder
	const n = 300
	for i := range n {
		fmt.Fprintf(&recs, `<ParameterRecordDataItem Index="%d" Length="65535"/>`, i)
	}
	doc, _ := limitDoc{modules: moduleXML("M", 5, recs.String(), "")}.parse(t)
	v := &validator{version: "2.4", conv: newConv(doc), sets: newValueSets()}
	items := doc.ProfileBody.ApplicationProcess.ModuleList.ModuleItems[0].VirtualSubmoduleList.VirtualSubmoduleItems[0].RecordDataList.ParameterRecordDataItems
	peak := uint64(0)
	afterRecord = func(kept []ParameterRecord) {
		if len(kept) == n {
			for _, r := range kept {
				peak += uint64(len(r.Default) + len(r.Fields) + len(r.Consts))
			}
		}
	}
	defer func() { afterRecord = nil }()
	v.checkRecords(func() string { return "p" }, items)
	if peak != 0 {
		t.Errorf("%d octets, fields and constants of checked records are kept", peak)
	}
}

// valueDoc has a record of refs fields that name one ValueItem of assigns
// values.
func valueDoc(t *testing.T, refs, assigns int, allowed string) (*Document, int) {
	var r, a strings.Builder
	for i := range refs {
		fmt.Fprintf(&r, `<Ref DataType="Unsigned32" ByteOffset="%d" DefaultValue="0" ValueItemTarget="VI" AllowedValues="%s"/>`, 4*i, allowed)
	}
	for i := range assigns {
		fmt.Fprintf(&a, `<Assign Content="%d" TextId="T"/>`, i)
	}
	return limitDoc{modules: moduleXML("M", 5, fmt.Sprintf(`<ParameterRecordDataItem Index="1" Length="%d">%s</ParameterRecordDataItem>`, 4*refs, r.String()), ""),
		dapRefs:    `<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1"/>`,
		valueLists: `<ValueItem ID="VI"><Assignments>` + a.String() + `</Assignments></ValueItem>`}.parse(t)
}

// TestValueItemShared: the fields that name one ValueItem share its values,
// and Check works through them once.
func TestValueItemShared(t *testing.T) {
	doc, size := valueDoc(t, 1000, 2000, strings.TrimSpace(strings.Repeat("0..1999 ", 50)))
	recs := must[[]ParameterRecord](t)(SubmoduleParameters(doc, "", 5, 2))
	f := recs[0].Fields
	if len(f) != 1000 || len(f[0].Values) != 2000 || &f[0].Values[0] != &f[999].Values[0] {
		t.Fatal("the fields do not share the values")
	}
	sets := newValueSets()
	if is := recs[0].check(sets); len(is) != 0 {
		t.Fatalf("issues %+v", is[0])
	}
	if used := maxValueChecks - sets.left; used != 2000 {
		t.Errorf("%d values worked through for 2000", used)
	}
	if n := allocated(func() { Check(doc) }); n > uint64(60*size) {
		t.Errorf("Check allocated %d octets for a document of %d", n, size)
	}
}

// TestValueChecksLimit: values beyond maxValueChecks are reported as not
// compared, and the sets kept are bounded.
func TestValueChecksLimit(t *testing.T) {
	values := func(n int) []ParameterValue {
		out := make([]ParameterValue, n)
		for i := range out {
			out[i].Content = "1"
		}
		return out
	}
	rec := func(v []ParameterValue) *ParameterRecord {
		return &ParameterRecord{Index: 1, Length: 1, Fields: []ParameterField{{Name: "F", DataType: DataTypeUnsigned8, Length: 1, Default: "2", Values: v}}}
	}
	s := newValueSets()
	s.left = 10
	if is := rec(values(10)).check(s); len(is) != 1 || is[0].Rule != RuleParameterDefault {
		t.Fatalf("at the limit: %+v", is)
	}
	if is := rec(values(1)).check(s); len(is) != 1 || is[0].Rule != RuleParameterAllowedValues || is[0].Severity != SeverityUnvalidated {
		t.Fatalf("beyond the limit: %+v", is)
	}
	s = newValueSets()
	for range 5 {
		rec(values(maxHeldValues/2 - 1)).check(s)
		if s.held > maxHeldValues || len(s.sets) > 2 {
			t.Fatalf("%d values in %d sets are kept", s.held, len(s.sets))
		}
	}
	// More values than a record lists issues for.
	bad := values(maxRecordIssues + 7)
	for i := range bad {
		bad[i].Content = "x"
	}
	r := rec(bad)
	r.Fields[0].Default = "1"
	is := r.Check()
	if last := is[len(is)-1]; len(is) != maxRecordIssues+1 || last.Rule != ruleLimit || !strings.Contains(last.Message, "8 more") {
		t.Fatalf("%d issues, last %+v", len(is), last)
	}
}

// TestSubslotExpansionBounded: the default subslots of all configurable
// submodules are bounded together, and a list costs what it holds.
func TestSubslotExpansionBounded(t *testing.T) {
	refs := func(n int) string {
		return strings.Repeat(`<SubmoduleItemRef SubmoduleItemTarget="C" UsedInSubslots="1000..5095"/>`, n)
	}
	doc := func(modules int) *Document {
		var m, r strings.Builder
		for i := range modules {
			m.WriteString(moduleXML(fmt.Sprintf("M%d", i), 10+i, "", refs(8)))
			fmt.Fprintf(&r, `<ModuleItemRef ModuleItemTarget="M%d" AllowedInSlots="1..9"/>`, i)
		}
		d, _ := limitDoc{dapRefs: r.String(), modules: m.String(), submodules: `<SubmoduleItem ID="C" SubmoduleIdentNumber="0x3"/>`}.parse(t)
		return d
	}
	const each = 8 * 4096
	if _, err := NewConfiguration(doc(maxPlacements/each), ""); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	if _, err := NewConfiguration(doc(maxPlacements/each+1), ""); !errors.Is(err, profinet.ErrResourceExhausted) {
		t.Fatalf("beyond the limit: %v", err)
	}
	o := &SubmoduleItemRef{SubmoduleItemTarget: "C", FixedInSubslots: "5 7..9 8", UsedInSubslots: "20"}
	c := newConv(doc(1))
	ow, err := c.newOwner("o", false, &UseableSubmodules{SubmoduleItemRefs: []*SubmoduleItemRef{o}}, "", false, nil, nil, map[string]*SubmoduleOption{})
	if err != nil {
		t.Fatal(err)
	}
	opt := ow.opts[0]
	if fmt.Sprint(opt.Defaults) != "[5 7 8 9]" {
		t.Errorf("defaults %v", opt.Defaults)
	}
	for s := range uint16(30) {
		if got, want := opt.Allows(s), s == 5 || s >= 7 && s <= 9 || s == 20; got != want {
			t.Errorf("subslot %d allowed: %v", s, got)
		}
	}
}

// TestPlanTypesOnce: a plan works a submodule type out once, whatever
// number of slots holds it, and its issues are bounded.
func TestPlanTypesOnce(t *testing.T) {
	var refs strings.Builder
	for range 60 {
		refs.WriteString(`<Ref DataType="Bit" ByteOffset="0" BitOffset="0" DefaultValue="0"/>`)
	}
	mod := moduleXML("M", 5, `<ParameterRecordDataItem Index="1" Length="1">`+refs.String()+`</ParameterRecordDataItem>`, "")
	doc, _ := limitDoc{dapRefs: `<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1..1439"/>`, modules: mod}.parse(t)
	m := must[*model.Device](t)(ToModel(doc, ""))
	made := 0
	afterType = func() { made++ }
	defer func() { afterType = nil }()
	p := must[*ParameterPlan](t)(PlanParameters(doc, m, PlanOptions{Defaults: true}))
	if len(p.Writes) != 1439 || made != 2 {
		t.Errorf("%d writes, %d submodule types worked out", len(p.Writes), made)
	}
	if n := len(p.Issues); n != maxPlanIssues+1 || p.Issues[n-1].Rule != ruleLimit {
		t.Errorf("%d issues, last %+v", n, p.Issues[n-1])
	}
	doc, _ = limitDoc{dapRefs: `<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1..1440"/>`, modules: mod}.parse(t)
	m = must[*model.Device](t)(ToModel(doc, ""))
	if _, err := PlanParameters(doc, m, PlanOptions{}); !errors.Is(err, profinet.ErrInvalidConfig) {
		t.Errorf("a model of 1441 submodules: %v", err)
	}
}

// TestParseBytesSize: ParseBytes refuses what Parse refuses.
func TestParseBytesSize(t *testing.T) {
	big := make([]byte, MaxDocumentSize+1)
	if _, err := ParseBytes(big); !errors.Is(err, profinet.ErrResourceExhausted) {
		t.Errorf("one octet more: %v", err)
	}
	if _, err := ParseBytes(big[:MaxDocumentSize]); !errors.Is(err, profinet.ErrMalformed) {
		t.Errorf("MaxDocumentSize: %v", err)
	}
}

// TestResolvePluggedRecords: a configuration with more plugged records
// than a model may have is refused.
func TestResolvePluggedRecords(t *testing.T) {
	var recs strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&recs, `<ParameterRecordDataItem Index="%d" Length="0"/>`, i)
	}
	for _, slots := range []int{65, 66} {
		doc, _ := limitDoc{dapRefs: fmt.Sprintf(`<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1..%d"/>`, slots), modules: moduleXML("M", 5, recs.String(), "")}.parse(t)
		_, err := must[*Configuration](t)(NewConfiguration(doc, "")).Resolve()
		if errors.Is(err, profinet.ErrInvalidConfig) != (slots > 65) || err != nil && slots == 65 {
			t.Errorf("%d slots of 1000 records: %v", slots, err)
		}
	}
}

// TestResolveStopsEarly: Resolve stops at the record bound and does not
// first make the records of every slot.
func TestResolveStopsEarly(t *testing.T) {
	var recs strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&recs, `<ParameterRecordDataItem Index="%d" Length="0"/>`, i)
	}
	cfg := func(slots int) *Configuration {
		doc, _ := limitDoc{dapRefs: fmt.Sprintf(`<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1..%d"/>`, slots), modules: moduleXML("M", 5, recs.String(), "")}.parse(t)
		return must[*Configuration](t)(NewConfiguration(doc, ""))
	}
	few, many := cfg(66), cfg(1300)
	a := allocated(func() { _, _ = few.Resolve() })
	b := allocated(func() { _, _ = many.Resolve() })
	if b > 2*a {
		t.Errorf("Resolve allocated %d octets for 1300 slots, %d for 66", b, a)
	}
}

// TestAllowedExponent: an AllowedValues takes an exponent of
// maxAllowedExponent and refuses a larger one before computing it.
func TestAllowedExponent(t *testing.T) {
	for _, sign := range []string{"", "-"} {
		if _, err := parseAllowedValues(fmt.Sprintf("1e%s%d", sign, maxAllowedExponent)); err != nil {
			t.Errorf("at the limit: %v", err)
		}
		if _, err := parseAllowedValues(fmt.Sprintf("1e%s%d", sign, maxAllowedExponent+1)); !errors.Is(err, profinet.ErrUnsupported) {
			t.Errorf("over the limit: %v", err)
		}
	}
}

func zeroRecords(n int) string {
	return strings.Repeat(`<ParameterRecordDataItem Index="1" Length="0"/>`, n)
}

// TestAnalyzeModelsRepeatedDAP: device access points that repeat an ID, or
// have none, are one model to ToModel, which is converted and held once; a
// record of no octets counts too.
func TestAnalyzeModelsRepeatedDAP(t *testing.T) {
	const n = 1000
	doc, _ := limitDoc{}.parse(t)
	dl := doc.ProfileBody.ApplicationProcess.DeviceAccessPointList
	first := dl.DeviceAccessPointItems[0]
	recs := make([]*ParameterRecordDataItem, n)
	for i := range recs {
		recs[i] = &ParameterRecordDataItem{Index: "1", Length: "0"}
	}
	first.VirtualSubmoduleList.VirtualSubmoduleItems[0].RecordDataList = &RecordDataList{ParameterRecordDataItems: recs}
	for i := range n {
		dl.DeviceAccessPointItems = append(dl.DeviceAccessPointItems, &DeviceAccessPointItem{ID: []string{"", first.ID}[i%2]})
	}
	var reps []ModelReport
	if got := held(t, func() []ModelReport { reps = must[[]ModelReport](t)(AnalyzeModels(doc)); return reps }); got > 5<<20 {
		t.Errorf("%d octets held", got)
	}
	want := must[*model.Device](t)(ToModel(doc, ""))
	for i, r := range reps {
		if r.Outcome != OutcomeConverted || len(r.Model.DAP.Submodules[0].Records) != len(want.DAP.Submodules[0].Records) {
			t.Fatalf("report %d: %s %s", i, r.Outcome, r.Error)
		}
	}
	if got := heldBy(want.DAP.Submodules); got != n*recordHeld {
		t.Errorf("%d records of no octets count for %d", n, got)
	}
}

// TestModuleIndexOnce: the modules are indexed once for all device access
// points.
func TestModuleIndexOnce(t *testing.T) {
	doc, _ := limitDoc{daps: 50, dapRefs: `<ModuleItemRef ModuleItemTarget="M" AllowedInSlots="1..100"/>`, modules: moduleXML("M", 5, "", "")}.parse(t)
	made := 0
	afterModuleIndex = func() { made++ }
	defer func() { afterModuleIndex = nil }()
	must[[]ModelReport](t)(AnalyzeModels(doc))
	if made != 1 {
		t.Errorf("%d indexes for 50 device access points", made)
	}
}

// TestPlanPluggedRecords: a plan of more records than a model may have
// plugged is refused before its writes are made.
func TestPlanPluggedRecords(t *testing.T) {
	for _, slots := range []int{65, 66} {
		doc, _ := limitDoc{dapRefs: fmt.Sprintf(`<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1..%d"/>`, slots), modules: moduleXML("M", 5, zeroRecords(1000), "")}.parse(t)
		m := must[*model.Device](t)(ToModel(doc, ""))
		p, err := PlanParameters(doc, m, PlanOptions{Defaults: true})
		if slots == 65 && (err != nil || len(p.Writes) != 65000) || slots == 66 && (!errors.Is(err, profinet.ErrInvalidConfig) || len(p.Writes) != 0) {
			t.Errorf("%d slots of 1000 records: %v", slots, err)
		}
	}
}

// TestResolveFailsOnce: a module whose default configuration does not
// resolve is worked out once, whatever number of references name it, and
// refused before its submodules are made.
func TestResolveFailsOnce(t *testing.T) {
	var subs strings.Builder
	for i := range 4 {
		fmt.Fprintf(&subs, `<SubmoduleItemRef SubmoduleItemTarget="C" UsedInSubslots="%d..%d"/>`, 2+i*4096, 1+(i+1)*4096)
	}
	cfg := func(refs int) *Configuration {
		doc, _ := limitDoc{dapRefs: strings.Repeat(`<ModuleItemRef ModuleItemTarget="M" AllowedInSlots="1..9"/>`, refs), modules: moduleXML("M", 5, "", subs.String()),
			submodules: `<SubmoduleItem ID="C" SubmoduleIdentNumber="0x7"/>`}.parse(t)
		return must[*Configuration](t)(NewConfiguration(doc, ""))
	}
	one, many := cfg(1), cfg(200)
	if m := must[*model.Device](t)(many.Resolve()); len(m.Catalog) != 0 {
		t.Fatalf("%d modules in the catalog", len(m.Catalog))
	}
	a := allocated(func() { _, _ = one.Resolve() })
	b := allocated(func() { _, _ = many.Resolve() })
	if b > 2*a+1<<16 {
		t.Errorf("Resolve allocated %d octets for 200 references, %d for one", b, a)
	}
}

// badValues is a record of fields that name a ValueItem of values no field
// can hold.
func badValues(typ DataType, fields int, contents ...string) *ParameterRecord {
	vs := make([]ParameterValue, len(contents))
	for i, c := range contents {
		vs[i].Content = c
	}
	r := &ParameterRecord{Index: 1, Length: uint16(fields)}
	for i := range fields {
		f := ParameterField{Name: "F", DataType: typ, Length: 1, ByteOffset: uint32(i), ValueItem: "V", Values: vs}
		if typ == DataTypeBit {
			f.Length, f.BitLength, f.BitOffset = 0, 1, uint8(i%8)
		}
		r.Fields = append(r.Fields, f)
	}
	return r
}

// TestBadValueText: a malformed value of any length is cut in the issues.
func TestBadValueText(t *testing.T) {
	for _, typ := range []DataType{DataTypeOctetString, DataTypeVisibleString} {
		all := badValues(typ, 100, strings.Repeat("z", 1<<16)).Check()
		if len(all) < 100 {
			t.Fatalf("%s: %d issues", typ, len(all))
		}
		for _, is := range all {
			if len(is.Message) > 1024 {
				t.Fatalf("%s: a message of %d octets", typ, len(is.Message))
			}
		}
	}
	rec := func(attrs, inner string) *Document {
		doc, _ := limitDoc{dapRefs: `<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1"/>`, modules: moduleXML("M", 5, `<ParameterRecordDataItem `+attrs+`>`+inner+`</ParameterRecordDataItem>`, "")}.parse(t)
		return doc
	}
	long := strings.Repeat("z", 1<<16)
	for name, doc := range map[string]*Document{
		"Const data":   rec(`Index="1" Length="4"`, `<Const Data="`+long+`"/>`),
		"record index": rec(`Index="`+long+`" Length="4"`, ""),
		"length":       rec(`Index="1" Length="`+long+`"`, ""),
		"data type":    rec(`Index="1" Length="4"`, `<Ref DataType="`+long+`" ByteOffset="0" DefaultValue="0"/>`),
		"byte offset":  rec(`Index="1" Length="4"`, `<Ref DataType="Unsigned8" ByteOffset="`+long+`" DefaultValue="0"/>`),
	} {
		if _, err := ToModel(doc, ""); err == nil || len(err.Error()) > 1024 {
			t.Errorf("%s: an error of %d octets", name, len(fmt.Sprint(err)))
		}
	}
}

// TestBadValuesListedOnce: the values of a ValueItem that a kind of field
// cannot hold are written out for the first such field; the others say how
// many there are.
func TestBadValuesListedOnce(t *testing.T) {
	contents := make([]string, 100)
	for i := range contents {
		contents[i] = "2"
	}
	r := badValues(DataTypeBit, 50, contents...)
	for i := range r.Fields {
		r.Fields[i].Default, r.Fields[i].ValueItem = "0", "V"
	}
	var bad, short []Issue
	for _, i := range r.Check() {
		if i.Rule != RuleParameterAllowedValues {
			continue
		}
		if strings.Contains(i.Message, `100 values of ValueItem "V"`) {
			short = append(short, i)
		} else {
			bad = append(bad, i)
		}
	}
	if len(bad) != 100 || len(short) != 49 {
		t.Fatalf("%d values listed and %d fields that refer to them", len(bad), len(short))
	}
	// A message is that of every field of the kind: it names no place.
	if m := bad[0].Message; strings.Contains(m, "0.0") || !strings.Contains(m, "1 bits") {
		t.Errorf("message %q", m)
	}
}

// TestValueCost: a long value counts for its length.
func TestValueCost(t *testing.T) {
	r := badValues(DataTypeVisibleString, 1, strings.Repeat("z", 64*1000))
	s := newValueSets()
	for n := 1; n <= 3; n++ {
		r.Fields[0].Length = n
		r.Length = uint16(n)
		r.check(s)
		if used := maxValueChecks - s.left; used != n*1001 {
			t.Fatalf("%d kinds of field: %d", n, used)
		}
	}
}

// TestAnalyzeModelsSlotsHeld: the slots of the references count too: a
// document of many of them is reported as beyond the limit.
func TestAnalyzeModelsSlotsHeld(t *testing.T) {
	const daps = 1100
	doc, _ := limitDoc{dapRefs: `<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1..4096"/>`, modules: moduleXML("M", 5, "", "")}.parse(t)
	dl := doc.ProfileBody.ApplicationProcess.DeviceAccessPointList
	for i := range daps {
		d := *dl.DeviceAccessPointItems[0]
		d.ID = fmt.Sprint("E", i)
		dl.DeviceAccessPointItems = append(dl.DeviceAccessPointItems, &d)
	}
	reps := must[[]ModelReport](t)(AnalyzeModels(doc))
	last := reps[len(reps)-1]
	if first := reps[0]; first.Outcome != OutcomeConverted || len(first.Modules[0].ConfiguredSlots) != 4096 {
		t.Errorf("the first report: %s, %d slots", first.Outcome, len(first.Modules[0].ConfiguredSlots))
	}
	if last.Outcome != OutcomeResourceExhausted || last.Modules[0].ReferenceOutcome != OutcomeResourceExhausted || last.Modules[0].ConfiguredSlots != nil {
		t.Errorf("the last report: %s, reference %s, %d slots", last.Outcome, last.Modules[0].ReferenceOutcome, len(last.Modules[0].ConfiguredSlots))
	}
}

// TestAnalyzeModelsIncomplete: what every model needs is missing for each.
func TestAnalyzeModelsIncomplete(t *testing.T) {
	doc, _ := limitDoc{daps: 2}.parse(t)
	doc.ProfileBody.DeviceIdentity = nil
	for _, r := range must[[]ModelReport](t)(AnalyzeModels(doc)) {
		if r.Outcome != OutcomeMalformed {
			t.Errorf("%s: %s", r.DAP, r.Outcome)
		}
	}
}

// TestConfigurationRecordOctets: the records of the modules a configuration
// offers are bounded together.
func TestConfigurationRecordOctets(t *testing.T) {
	var refs, mods strings.Builder
	for i := range MaxModelRecordOctets/65535 + 1 {
		fmt.Fprintf(&refs, `<ModuleItemRef ModuleItemTarget="M%d" AllowedInSlots="1"/>`, i)
		mods.WriteString(moduleXML(fmt.Sprintf("M%d", i), 10+i, bigRecord, ""))
	}
	doc, _ := limitDoc{dapRefs: refs.String(), modules: mods.String()}.parse(t)
	if _, err := NewConfiguration(doc, ""); !errors.Is(err, profinet.ErrResourceExhausted) {
		t.Errorf("%v", err)
	}
}

// TestPlanRecordOctets: the octets of a plan are bounded for a model that
// is not ToModel's.
func TestPlanRecordOctets(t *testing.T) {
	doc, _ := limitDoc{dapRefs: `<ModuleItemRef ModuleItemTarget="M" FixedInSlots="1"/>`, modules: moduleXML("M", 5, bigRecord, "")}.parse(t)
	m := must[*model.Device](t)(ToModel(doc, ""))
	for n := range uint16(MaxModelRecordOctets/65535 + 1) {
		s := m.Slots[0]
		s.Number = n + 2
		m.Slots = append(m.Slots, s)
	}
	if _, err := PlanParameters(doc, m, PlanOptions{Defaults: true}); !errors.Is(err, profinet.ErrResourceExhausted) {
		t.Errorf("%v", err)
	}
}

// TestAssignedNoNumber: a value that is no number is none of the set's.
func TestAssignedNoNumber(t *testing.T) {
	if (&valueSet{}).assigned(&ParameterField{DataType: DataTypeUnsigned8}, "x") {
		t.Error("assigned")
	}
}

// TestNumberTextsClipped: the error about a number or a list does not
// repeat a text of any length: each device access point reports it.
func TestNumberTextsClipped(t *testing.T) {
	long := strings.Repeat("x", 1<<20)
	doc, _ := limitDoc{daps: 100}.parse(t)
	for _, set := range []func(string){
		func(s string) { doc.ProfileBody.DeviceIdentity.VendorID = s },
		func(s string) { doc.ProfileBody.DeviceIdentity.DeviceID = s },
	} {
		set(long)
		for _, r := range must[[]ModelReport](t)(AnalyzeModels(doc)) {
			if r.Outcome != OutcomeMalformed || len(r.Error) > 300 {
				t.Fatalf("%s: %s, %d octets", r.DAP, r.Outcome, len(r.Error))
			}
		}
		set("1")
	}
	_, e1 := parseInt(long, 8)
	_, e2 := parseInt("1"+long, 8)
	_, e3 := ParseValueList(long, 1)
	_, e4 := ParseValueList("1.."+long, 1)
	_, e5 := ParseValueList(strings.Repeat("1 ", 1<<19), 1)
	for i, err := range []error{e1, e2, e3, e4, e5} {
		if err == nil || len(err.Error()) > 300 {
			t.Errorf("%d: %.400v", i, err)
		}
	}
}

// TestResolveTooManyOnce: a module that is too large with its configurable
// submodules is worked out once for all its references.
func TestResolveTooManyOnce(t *testing.T) {
	refs := `<SubmoduleItemRef SubmoduleItemTarget="C" UsedInSubslots="2..1441"/>`
	doc, _ := limitDoc{dapRefs: `<ModuleItemRef ModuleItemTarget="M" AllowedInSlots="1..100"/>`, modules: moduleXML("M", 5, "", refs), submodules: `<SubmoduleItem ID="C" SubmoduleIdentNumber="0x3"/>`}.parse(t)
	c := must[*Configuration](t)(NewConfiguration(doc, ""))
	mo, cp := c.modules[0], newCopies()
	_, err := mo.resolve(0, nil, cp)
	if !errors.Is(err, profinet.ErrInvalidConfig) {
		t.Fatal(err)
	}
	if again := cp.failed[mo.owner]; again != err {
		t.Errorf("kept: %v", again)
	}
}

// TestPlanModuleIndexOnce: a plan goes through the module references once,
// whatever number of modules is plugged.
func TestPlanModuleIndexOnce(t *testing.T) {
	var refs, mods strings.Builder
	for i := range 50 {
		fmt.Fprintf(&refs, `<ModuleItemRef ModuleItemTarget="M%d" FixedInSlots="%d"/>`, i, i+1)
		mods.WriteString(moduleXML(fmt.Sprintf("M%d", i), 10+i, "", ""))
	}
	doc, _ := limitDoc{dapRefs: refs.String(), modules: mods.String()}.parse(t)
	m := must[*model.Device](t)(ToModel(doc, ""))
	made := 0
	afterModuleIndex = func() { made++ }
	defer func() { afterModuleIndex = nil }()
	must[*ParameterPlan](t)(PlanParameters(doc, m, PlanOptions{Defaults: true}))
	if made != 1 {
		t.Errorf("%d indexes for 50 modules", made)
	}
}

// TestValuesListedAfterAFullRecord: a record whose issues had no room for
// the values a field cannot hold does not stand for having listed them.
func TestValuesListedAfterAFullRecord(t *testing.T) {
	var bad strings.Builder
	for i := range maxRecordIssues + 1 {
		fmt.Fprintf(&bad, `<Ref DataType="Unsigned8" ByteOffset="%d" DefaultValue="1" AllowedValues="x"/>`, i+1)
	}
	const ref = `<Ref DataType="Unsigned8" ByteOffset="0" DefaultValue="1" ValueItemTarget="VI"/>`
	recs := fmt.Sprintf(`<ParameterRecordDataItem Index="1" Length="%d">%s%s</ParameterRecordDataItem>`, maxRecordIssues+2, bad.String(), ref) +
		`<ParameterRecordDataItem Index="2" Length="1">` + ref + `</ParameterRecordDataItem>`
	doc, _ := limitDoc{modules: moduleXML("M", 5, recs, ""), valueLists: `<ValueItem ID="VI"><Assignments><Assign Content="1" TextId="T"/><Assign Content="300" TextId="T"/><Assign Content="400" TextId="T"/></Assignments></ValueItem>`}.parse(t)
	listed := map[string]bool{}
	for _, is := range Check(doc).Issues {
		if is.Rule == RuleParameterAllowedValues && !strings.Contains(is.Message, "is not a list of numbers") {
			listed[is.Message] = true
			if strings.Contains(is.Message, "as those of the first field") {
				t.Errorf("%s: %s", is.Path, is.Message)
			}
		}
	}
	if len(listed) != 2 {
		t.Errorf("listed: %v", listed)
	}
}
