package grants

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	tAddrA = "g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg"
	tAddrS = "g1vtq652dk2tdznznxdn0m9jsmuruq0wlvtqfhz8"
	tAddrF = "g1sm2t7za0ccyheep280ne4g2rtkz5wyj48nq3u3"
)

func TestValidBech32(t *testing.T) {
	for _, tc := range []struct {
		addr string
		ok   bool
	}{
		{tAddrA, true},
		{tAddrS, true},
		{tAddrF, true},
		{"g1sm2t7za0ccyheep280ne4g2rtkz5wyj48nq3u4", false}, // one char off
		{"g1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq", false},
		{"cosmos1xyz", false},
	} {
		if got := ValidBech32(tc.addr); got != tc.ok {
			t.Errorf("ValidBech32(%q) = %v, want %v", tc.addr, got, tc.ok)
		}
	}
}

func TestExtractPaths(t *testing.T) {
	for _, tc := range []struct {
		in, rest string
		want     []string
	}{
		{"gno.land/r/a/b", "", []string{"gno.land/r/a/b"}},
		{"https://onyx.testnets.gno.land/r/dice/game:play", "", []string{"gno.land/r/dice/game"}},
		{"see latest.testnets.gno.land/r/x/y, then gno.land/p/x/lib.", "", []string{"gno.land/r/x/y", "gno.land/p/x/lib"}},
		{"https://gnoweb.onyx.example.com/r/prose/board/render.gno", "", []string{"gno.land/r/prose/board"}},
		{"http://localhost:8888/r/a/b$source&file=a.gno", "", []string{"gno.land/r/a/b"}},
		{"gno.land/r/" + tAddrS + "/quest", "", []string{"gno.land/r/" + tAddrS + "/quest"}},
		{"gno.land/r/onlyns and gno.land/r/", "", nil},
		{"https://github.com/x/r/y", "", nil}, // not gno: /x/r/y does not start with /r/
	} {
		got, rest := ExtractPaths(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ExtractPaths(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if strings.Contains(rest, tAddrS) {
			t.Errorf("ExtractPaths(%q) left the namespace address in %q", tc.in, rest)
		}
	}
}

func TestParseListSheet(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "screening.csv"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := ParseList(data)
	if err != nil {
		t.Fatal(err)
	}
	if !l.CSV {
		t.Fatal("fixture not read as the sheet")
	}
	type b struct {
		Name  string
		Paths []string
		Addrs []string
	}
	var got []b
	for _, x := range l.Builds {
		got = append(got, b{x.Name, x.Paths, x.Addrs})
	}
	want := []b{
		{"Tavern Dice", []string{"gno.land/r/dice/game", "gno.land/p/dice/rng"}, nil},
		{"Namespaced Quest", []string{"gno.land/r/" + tAddrS + "/quest"}, nil},
		{"Prose Board", []string{"gno.land/r/prose/board"}, nil},
		{"Address Only", nil, []string{tAddrF}},
		{"Ghost Realm", []string{"gno.land/r/ghost/nothing"}, nil},
		{"No Path", nil, nil},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("builds:\n got %+v\nwant %+v", got, want)
	}
	if l.Builds[0].Page != "https://dorahacks.io/buidl/101" || l.Builds[0].Row != 4 {
		t.Errorf("first build page/row = %q/%d", l.Builds[0].Page, l.Builds[0].Row)
	}
	wantStatus := map[string]int{StatusPassed: 6, "Did not pass": 1, "In review": 1, "other": 1}
	if !reflect.DeepEqual(l.Status, wantStatus) {
		t.Errorf("status = %v, want %v", l.Status, wantStatus)
	}
	// CRLF and a BOM do not change the hash.
	crlf := append([]byte("\xef\xbb\xbf"), []byte(strings.ReplaceAll(string(data), "\n", "\r\n"))...)
	if l2, err := ParseList(crlf); err != nil || l2.Hash != l.Hash || len(l2.Builds) != 6 {
		t.Errorf("CRLF+BOM: err %v, hash %s vs %s, %d builds", err, l2.Hash, l.Hash, len(l2.Builds))
	}
}

func TestParseListPlainAndCaps(t *testing.T) {
	l, err := ParseList([]byte("# batch 2\n" + tAddrF + "\n\ngno.land/r/dice/game\nhttps://onyx.testnets.gno.land/r/prose/board\n"))
	if err != nil || l.CSV || len(l.Builds) != 3 {
		t.Fatalf("plain: %v csv=%v %+v", err, l != nil && l.CSV, l)
	}
	if l.Builds[0].Addrs[0] != tAddrF || l.Builds[2].Paths[0] != "gno.land/r/prose/board" {
		t.Errorf("plain builds = %+v", l.Builds)
	}
	if _, err := ParseList([]byte(strings.Repeat("x", MaxListBytes+1))); err == nil {
		t.Error("an oversized list was accepted")
	}
	if _, err := ParseList([]byte(strings.Repeat("gno.land/r/a/b\n", MaxListRows+1))); err == nil {
		t.Error("a list over the row cap was accepted")
	}
	hdr := "#,Build,Status,Realm or package path\n"
	if _, err := ParseList([]byte(hdr + strings.Repeat("1,x,Passed to next round,gno.land/r/a/b\n", MaxListRows+1))); err == nil {
		t.Error("a sheet over the row cap was accepted")
	}
}

// The deployer is paid, not the namespace: Namespaced Quest lives under the
// sender's namespace but was deployed by tAddrA.
func TestResolve(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "screening.csv"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := ParseList(data)
	if err != nil {
		t.Fatal(err)
	}
	const dice, board = "g1dicedeployer", "g1boarddeployer"
	pkgs := map[string]string{
		"gno.land/r/dice/game":            dice,
		"gno.land/p/dice/rng":             dice,
		"gno.land/r/" + tAddrS + "/quest": tAddrA,
		"gno.land/r/prose/board":          board,
		"gno.land/r/bad/thing":            "g1rejected",
		"gno.land/r/wip/thing":            "g1inreview",
	}
	creators := map[string]bool{tAddrF: true}
	for _, c := range pkgs {
		creators[c] = true
	}
	res := l.Resolve(func(p string) (string, bool) { c, ok := pkgs[p]; return c, ok }, func(a string) bool { return creators[a] })
	want := map[string][]string{
		dice:   {"Tavern Dice"},
		tAddrA: {"Namespaced Quest"},
		board:  {"Prose Board"},
		tAddrF: {"Address Only"},
	}
	if !reflect.DeepEqual(res.Creators, want) {
		t.Errorf("creators = %v, want %v", res.Creators, want)
	}
	if res.Creators[tAddrS] != nil {
		t.Error("the path namespace was paid instead of the deployer")
	}
	var un []string
	for _, b := range res.Unmatched {
		un = append(un, b.Name+" "+b.Page)
	}
	if wantUn := []string{"Ghost Realm https://dorahacks.io/buidl/105", "No Path https://dorahacks.io/buidl/108"}; !reflect.DeepEqual(un, wantUn) {
		t.Errorf("unmatched = %q, want %q", un, wantUn)
	}

	// A path into a realm's subpath maps through its longest package prefix;
	// an address that deployed nothing is unmatched.
	l2, _ := ParseList([]byte("gno.land/r/dice/game/sub/page\n" + tAddrS + "\n"))
	res2 := l2.Resolve(func(p string) (string, bool) { c, ok := pkgs[p]; return c, ok }, func(a string) bool { return creators[a] })
	if len(res2.Creators) != 1 || res2.Creators[dice] == nil || len(res2.Unmatched) != 1 {
		t.Errorf("prefix/unknown address: %+v", res2)
	}
}

// The mode and the list hash change the state directory key; the sequence
// still does.
func TestListIDPins(t *testing.T) {
	base := Plan{From: tAddrF, Payments: []Payment{{tAddrA, 50}}, Sequence: 3, Mode: ModeNew}
	ids := map[string]string{}
	for name, p := range map[string]Plan{
		"base":  base,
		"topup": {From: base.From, Payments: base.Payments, Sequence: 3, Mode: ModeTopup},
		"list":  {From: base.From, Payments: base.Payments, Sequence: 3, Mode: ModeNew, ListHash: strings.Repeat("a", 64)},
		"seq":   {From: base.From, Payments: base.Payments, Sequence: 4, Mode: ModeNew},
	} {
		id := p.ListID()
		if other, dup := ids[id]; dup {
			t.Errorf("%s and %s share list id %s", name, other, id)
		}
		ids[id] = name
	}
	sh, err := Script(Plan{From: tAddrF, Payments: base.Payments, Sequence: 3, Mode: ModeTopup, ListHash: strings.Repeat("b", 64)})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`MODE="topup"`, `LIST_SHA256="` + strings.Repeat("b", 64) + `"`, `${FROM}/${MODE}-`} {
		if !strings.Contains(sh, want) {
			t.Errorf("script lacks %q", want)
		}
	}
}
