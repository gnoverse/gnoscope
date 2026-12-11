package grants

import (
	"flag"
	"os"
	"path/filepath"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/*.golden")

func TestSplitVersion(t *testing.T) {
	for _, tc := range []struct {
		path string
		base string
		v    int
	}{
		{"gno.land/r/a/x", "gno.land/r/a/x", -1},
		{"gno.land/r/a/x/v0", "gno.land/r/a/x", 0},
		{"gno.land/r/a/x/v2", "gno.land/r/a/x", 2},
		{"gno.land/r/a/x/v12", "gno.land/r/a/x", 12},
		{"gno.land/r/a/xv3", "gno.land/r/a/x", 3},
		{"gno.land/r/a/x_v4", "gno.land/r/a/x", 4},
		{"gno.land/r/a/x-v5", "gno.land/r/a/x", 5},
		{"gno.land/r/a/dev", "gno.land/r/a/dev", -1},
		{"gno.land/r/a/v", "gno.land/r/a/v", -1},
		{"gno.land/r/a/x/v2/sub", "gno.land/r/a/x/v2/sub", -1},
	} {
		base, v := SplitVersion(tc.path)
		if base != tc.base || v != tc.v {
			t.Errorf("SplitVersion(%q) = %q, %d; want %q, %d", tc.path, base, v, tc.base, tc.v)
		}
	}
}

func TestLatest(t *testing.T) {
	a, b := "g1a", "g1b"
	in := []Pkg{
		{Path: "gno.land/r/a/x", Creator: a, Height: 1},
		{Path: "gno.land/r/a/x/v2", Creator: a, Height: 5},
		{Path: "gno.land/r/a/x/v1", Creator: a, Height: 9},
		{Path: "gno.land/r/a/yv3", Creator: a, Height: 2},
		{Path: "gno.land/r/a/y", Creator: a, Height: 8},
		{Path: "gno.land/p/a/x", Creator: a, Height: 1},
		{Path: "gno.land/r/b/x/v2", Creator: b, Height: 1},
		{Path: "gno.land/r/b/x/v2", Creator: b, Height: 3}, // same version, later height wins
	}
	got := Latest(in)
	want := []Pkg{in[1], in[3], in[5], in[7]}
	if len(got) != len(want) {
		t.Fatalf("Latest = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Latest[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestGrantRule(t *testing.T) {
	g := int64(Ugnot)
	for _, tc := range []struct {
		name          string
		cost, recv    int64
		due, delta    int64
	}{
		{"nothing spent still gets the minimum", 0, 0, 50, 50},
		{"under 50", 12 * g, 0, 50, 50},
		{"exactly 50", 50 * g, 0, 50, 50},
		{"just above 50", 50*g + 1, 0, 100, 100},
		{"max hackathon build", 283 * g, 0, 300, 300},
		{"paid in full", 34 * g, 50 * g, 50, 0},
		{"overpaid", 34 * g, 120 * g, 50, 0},
		{"short by 1 ugnot pays a whole step", 120 * g, 150*g - 1, 150, 50},
		{"short by 60 pays 100", 160 * g, 140 * g, 200, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			due := Due(tc.cost)
			if due != tc.due {
				t.Fatalf("Due(%d) = %d, want %d", tc.cost, due, tc.due)
			}
			if d := Delta(due, tc.recv); d != tc.delta {
				t.Fatalf("Delta(%d, %d) = %d, want %d", due, tc.recv, d, tc.delta)
			}
		})
	}
}

func TestGasFee(t *testing.T) {
	for _, tc := range []struct {
		n        int
		gas, fee int64
	}{
		{1, 1424850, 2138},
		{100, 36604500, 54907},
		{170, 61479000, 92219},
	} {
		if g := Gas(tc.n); g != tc.gas {
			t.Errorf("Gas(%d) = %d, want %d", tc.n, g, tc.gas)
		}
		if f := Fee(Gas(tc.n)); f != tc.fee {
			t.Errorf("Fee(Gas(%d)) = %d, want %d", tc.n, f, tc.fee)
		}
	}
}

func TestScriptGolden(t *testing.T) {
	p := Plan{
		From:   "g1ugke9x9ylrlex0lxcgw7eu0mdftvcrgglru0l0",
		Funder: "g1sm2t7za0ccyheep280ne4g2rtkz5wyj48nq3u3",
		Payments: []Payment{
			{"g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg", 50},
			{"g17dvvky49vjqj6a4cjhwcvzctteqjm9stee000h", 100},
		},
	}
	got, err := Script(p)
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "script.golden")
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("script differs from %s; rerun with -update and review the diff", golden)
	}
	if f := p.FundGnot(); f != 152 {
		t.Errorf("FundGnot = %d, want 152", f)
	}
}

func TestScriptRefuses(t *testing.T) {
	ok := []Payment{{"g15crxnxd79syggtha6ymfhy8m8a4ytqel58cwkg", 50}}
	for _, tc := range []struct {
		name string
		p    Plan
	}{
		{"bad from", Plan{From: "g1x; rm -rf /", Payments: ok}},
		{"bad funder", Plan{From: ok[0].Addr, Funder: "$(id)", Payments: ok}},
		{"empty", Plan{From: ok[0].Addr}},
		{"bad payee", Plan{From: ok[0].Addr, Payments: []Payment{{"g1'", 50}}}},
		{"zero", Plan{From: ok[0].Addr, Payments: []Payment{{ok[0].Addr, 0}}}},
	} {
		if _, err := Script(tc.p); err == nil {
			t.Errorf("%s: Script accepted %+v", tc.name, tc.p)
		}
	}
}
