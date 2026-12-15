package httpapi

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gnoverse/gnoscope/pkg/grants"
	"github.com/gnoverse/gnoscope/pkg/store"
)

func TestGrantKind(t *testing.T) {
	for _, tc := range []struct {
		name            string
		received, delta int64
		want            string
	}{
		{"first grant", 0, 100, grantKindNew},
		{"top-up", 50 * grants.Ugnot, 50, grantKindTopup},
		{"paid in full", 100 * grants.Ugnot, 0, grantKindSettled},
		{"overpaid", 200 * grants.Ugnot, -100, grantKindSettled},
		{"mode new zeroes a received row", 50 * grants.Ugnot, 0, grantKindSettled},
		{"nothing due, nothing received", 0, 0, grantKindSettled},
	} {
		if got := grantKind(grantRow{Received: tc.received, Delta: tc.delta}); got != tc.want {
			t.Errorf("%s: kind = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestGrantsGroups(t *testing.T) {
	type g = grantsGroup
	for _, tc := range []struct {
		name          string
		rows          []grantRow
		new, top, set g
	}{
		{name: "no rows"},
		{name: "one new", rows: []grantRow{{Delta: 150}}, new: g{1, 150, 0}},
		{
			name: "mixed",
			rows: []grantRow{
				{Delta: 100}, {Delta: 50},
				{Received: 50 * grants.Ugnot, Delta: 50},
				{Received: 100 * grants.Ugnot, Delta: 0}, {Received: 300 * grants.Ugnot, Delta: -150},
			},
			new: g{2, 150, 0}, top: g{1, 50, 50 * grants.Ugnot}, set: g{2, 0, 400 * grants.Ugnot},
		},
	} {
		n, tp, s := grantsGroups(tc.rows)
		if n != tc.new || tp != tc.top || s != tc.set {
			t.Errorf("%s: groups = %+v %+v %+v, want %+v %+v %+v", tc.name, n, tp, s, tc.new, tc.top, tc.set)
		}
	}
}

var (
	vizBadRe = regexp.MustCompile(`NaN|Inf|(?:x|y|width|height)="-`)
	vizSVGRe = regexp.MustCompile(`(?s)<svg class="viz".*?</svg>`)
)

func TestGrantsStatsRender(t *testing.T) {
	today := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	batch1 := []store.GrantDay{{Day: "2026-12-11", Ugnot: 6500 * grants.Ugnot}, {Day: "2026-12-14", Ugnot: 50 * grants.Ugnot}, {Day: "2025-01-01", Ugnot: 1}}
	for _, tc := range []struct {
		name  string
		rows  []grantRow
		mode  string
		daily []store.GrantDay
		err   error
		want  []string
	}{
		{name: "zero rows", mode: grants.ModeTopup, want: []string{"no rows", "nothing to pay", "no grant sends"}},
		{name: "zero rows, index error", mode: grants.ModeNew, err: errors.New("x"), want: []string{"send index unavailable", "top-ups not paid in mode new"}},
		{name: "one new row", mode: grants.ModeNew, daily: batch1,
			rows: []grantRow{{Addr: grantA, Builds: []string{"Dice <game>"}, CostUgnot: 60 * grants.Ugnot, Due: 100, Delta: 100}},
			want: []string{"new 1 · 100 GNOT", "Dice &lt;game&gt; · g15crx…cwkg", "2026-12-11 · 6,500.00 GNOT", "50 GNOT minimum"}},
		{name: "one settled row", mode: grants.ModeTopup,
			rows: []grantRow{{Addr: grantB, Received: 50 * grants.Ugnot, Due: 50}},
			want: []string{"0 new, 0 top-up, 1 settled", "nothing to pay"}},
		{name: "one zero-cost row", mode: grants.ModeTopup,
			rows: []grantRow{{Addr: grantB, Due: 50, Delta: 50}},
			want: []string{"top-up 0 · 0 GNOT"}},
	} {
		st := grantsBuildStats(tc.rows, tc.mode, tc.daily, tc.err, today)
		all := ""
		for i, h := range []string{string(st.Split), string(st.Due), string(st.Cost), string(st.Top), string(st.Daily)} {
			if !strings.HasPrefix(h, `<svg class="viz" viewBox="0 0 420 `) || !strings.Contains(h, "<title>") || !strings.Contains(h, `role="img" aria-label="`) || !strings.HasSuffix(h, "</svg>") {
				t.Errorf("%s: chart %d is not a labelled svg: %s", tc.name, i, h)
			}
			if m := vizBadRe.FindString(h); m != "" {
				t.Errorf("%s: chart %d holds %q: %s", tc.name, i, m, h)
			}
			all += h
		}
		for _, w := range tc.want {
			if !strings.Contains(all, w) {
				t.Errorf("%s: charts lack %q", tc.name, w)
			}
		}
	}
}

func TestGrantsDueBuckets(t *testing.T) {
	bs := grantsDueBuckets([]grantRow{{Due: 50, Delta: 50}, {Due: 150, Received: 1, Delta: 50}, {Due: 150}})
	if len(bs) != 3 || bs[0].Label != "50" || bs[2].Label != "150" || bs[0].N != [3]int{1, 0, 0} || bs[2].N != [3]int{0, 1, 1} {
		t.Errorf("buckets = %+v", bs)
	}
	if bs := grantsDueBuckets([]grantRow{{Due: 5000}}); len(bs) > 16 || bs[len(bs)-1].N[2] != 1 {
		t.Errorf("wide buckets = %+v", bs)
	}
	bs, step := grantsCostBuckets([]grantRow{{CostUgnot: 10 * grants.Ugnot}, {CostUgnot: 120 * grants.Ugnot}})
	if step != 10 || len(bs) != 13 || bs[1].N[2] != 1 || bs[12].N[2] != 1 {
		t.Errorf("cost buckets step %d = %+v", step, bs)
	}
}

func TestGrantsPageGlance(t *testing.T) {
	a, list := grantsListSetup(t)
	for _, tc := range []struct {
		mode string
		want []string
	}{
		{grants.ModeTopup, []string{`<span class="pill t-topup">top-up</span>`, `<span class="pill t-new">new</span>`, "received before, still owed"}},
		{grants.ModeNew, []string{"top-ups are not paid in mode new", `<span class="pill">paid</span>`}},
	} {
		page := grantsPost(t, a, map[string]string{"from": grantFrom, "list": list, "mode": tc.mode}, "").Body.String()
		want := append(tc.want, "Batch at a glance", time.Now().UTC().Format("2006-01-02")+" · 50.00 GNOT", "<th>type</th>")
		for _, w := range want {
			if !strings.Contains(page, w) {
				t.Errorf("mode %s: page lacks %q", tc.mode, w)
			}
		}
		svgs := vizSVGRe.FindAllString(page, -1)
		if len(svgs) != 5 {
			t.Errorf("mode %s: %d charts, want 5", tc.mode, len(svgs))
		}
		for _, s := range svgs {
			if m := vizBadRe.FindString(s); m != "" {
				t.Errorf("mode %s: chart holds %q: %s", tc.mode, m, s)
			}
		}
	}
}
