package httpapi

import (
	"fmt"
	"html/template"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gnoverse/gnoscope/pkg/grants"
	"github.com/gnoverse/gnoscope/pkg/store"
)

// Display only: nothing in this file feeds an amount, the CSV or the script.
// It reads the rows the page already computed (Received, Delta, Due,
// CostUgnot, Builds) and the grant sends per day.

const (
	grantKindNew     = "new"
	grantKindTopup   = "topup"
	grantKindSettled = "settled"

	// grantsDailyDays caps the "received over time" chart and its query.
	grantsDailyDays = 90
	// vizW is every chart's viewBox width; the SVG scales to its column.
	vizW = 420
)

// grantKind groups a row by the two values the page computed for it: nothing
// left to pay is settled, else a first grant (nothing received) is new, and
// the rest are top-ups. In mode new a received row has Delta 0: settled.
func grantKind(r grantRow) string {
	switch {
	case r.Delta <= 0:
		return grantKindSettled
	case r.Received > 0:
		return grantKindTopup
	default:
		return grantKindNew
	}
}

// grantsGroup: N rows; Pay, GNOT, what they get now; Received, ugnot, what
// they got before.
type grantsGroup struct {
	N        int
	Pay      int64
	Received int64
}

type grantsStats struct {
	New, Topup, Settled grantsGroup
	ModeNew             bool
	Split, Due, Cost    template.HTML
	Top, Daily          template.HTML
}

func grantsGroups(rows []grantRow) (n, t, s grantsGroup) {
	for _, r := range rows {
		g := &s
		switch grantKind(r) {
		case grantKindNew:
			g = &n
		case grantKindTopup:
			g = &t
		}
		g.N++
		g.Received += r.Received
		if r.Delta > 0 {
			g.Pay += r.Delta
		}
	}
	return n, t, s
}

func grantsBuildStats(rows []grantRow, mode string, daily []store.GrantDay, dailyErr error, today time.Time) *grantsStats {
	st := &grantsStats{ModeNew: mode == grants.ModeNew}
	st.New, st.Topup, st.Settled = grantsGroups(rows)
	st.Split = vizSplit(st)
	st.Due = vizDue(rows)
	st.Cost = vizCost(rows)
	st.Top = vizTop(rows)
	st.Daily = vizDaily(daily, dailyErr, today)
	return st
}

var esc = template.HTMLEscapeString

// f formats a coordinate: never NaN, never negative.
func f(x float64) string {
	if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 {
		x = 0
	}
	return strconv.FormatFloat(x, 'f', 1, 64)
}

func vizOpen(b *strings.Builder, h int, label string) {
	fmt.Fprintf(b, `<svg class="viz" viewBox="0 0 %d %d" role="img" aria-label="%s"><title>%s</title>`, vizW, h, esc(label), esc(label))
}

func vizEmpty(label, msg string) template.HTML {
	var b strings.Builder
	vizOpen(&b, 40, label)
	fmt.Fprintf(&b, `<text x="0" y="24" class="m">%s</text></svg>`, esc(msg))
	return template.HTML(b.String())
}

func kindLabel(k string) string {
	if k == grantKindTopup {
		return "top-up"
	}
	return k
}

// vizSplit: one stacked bar of the GNOT to send now, new vs top-up.
func vizSplit(st *grantsStats) template.HTML {
	total := st.New.Pay + st.Topup.Pay
	topLbl := fmt.Sprintf("top-up %d · %s GNOT", st.Topup.N, groupThousands(st.Topup.Pay))
	if st.ModeNew {
		topLbl = "top-ups not paid in mode new"
	}
	newLbl := fmt.Sprintf("new %d · %s GNOT", st.New.N, groupThousands(st.New.Pay))
	label := fmt.Sprintf("GNOT to send now: %s; %s", newLbl, topLbl)
	var b strings.Builder
	vizOpen(&b, 58, label)
	if total <= 0 {
		fmt.Fprintf(&b, `<rect x="0" y="4" width="%d" height="22" rx="4" class="k-empty"/>`, vizW)
	} else {
		x := 0.0
		segs := []struct {
			k string
			v int64
			t string
		}{{grantKindNew, st.New.Pay, newLbl}, {grantKindTopup, st.Topup.Pay, topLbl}}
		for i, s := range segs {
			if s.v <= 0 {
				continue
			}
			w := float64(vizW) * float64(s.v) / float64(total)
			gap := 0.0
			if i == 0 && segs[1].v > 0 {
				gap = 2
			}
			fmt.Fprintf(&b, `<rect x="%s" y="4" width="%s" height="22" rx="4" class="k-%s"><title>%s</title></rect>`, f(x), f(w-gap), s.k, esc(s.t))
			x += w
		}
	}
	fmt.Fprintf(&b, `<rect x="0" y="40" width="9" height="9" rx="2" class="k-new"/><text x="14" y="49">%s</text>`, esc(newLbl))
	fmt.Fprintf(&b, `<rect x="%d" y="40" width="9" height="9" rx="2" class="k-topup"/><text x="%d" y="49" text-anchor="end">%s</text></svg>`, vizW-9, vizW-14, esc(topLbl))
	return template.HTML(b.String())
}

// histBucket counts rows per kind: [new, topup, settled].
type histBucket struct {
	Label string
	N     [3]int
}

func kindIndex(k string) int {
	switch k {
	case grantKindNew:
		return 0
	case grantKindTopup:
		return 1
	}
	return 2
}

var vizKinds = [3]string{grantKindNew, grantKindTopup, grantKindSettled}

// vizHist draws stacked count bars. ref >= 0 draws a dashed line at that
// position, in buckets from the left edge.
func vizHist(label, caption string, bs []histBucket, ref float64, refLbl string) template.HTML {
	maxN := 0
	for _, bk := range bs {
		maxN = max(maxN, bk.N[0]+bk.N[1]+bk.N[2])
	}
	if maxN == 0 {
		return vizEmpty(label, "no rows")
	}
	const h, top, bottom, left, right = 200, 22.0, 160.0, 2.0, float64(vizW) - 2
	var b strings.Builder
	vizOpen(&b, h, label)
	slot := (right - left) / float64(len(bs))
	bw := math.Max(slot-2, 1)
	every := (len(bs) + 7) / 8
	fmt.Fprintf(&b, `<line x1="0" x2="%d" y1="%s" y2="%s" class="ax"/>`, vizW, f(bottom), f(bottom))
	for i, bk := range bs {
		x := left + float64(i)*slot + (slot-bw)/2
		y := bottom
		n := bk.N[0] + bk.N[1] + bk.N[2]
		fmt.Fprintf(&b, `<g><title>%s: %d new, %d top-up, %d settled</title>`, esc(bk.Label), bk.N[0], bk.N[1], bk.N[2])
		for k, c := range bk.N {
			if c == 0 {
				continue
			}
			sh := float64(c) / float64(maxN) * (bottom - top)
			y -= sh
			fmt.Fprintf(&b, `<rect x="%s" y="%s" width="%s" height="%s" class="k k-%s"/>`, f(x), f(y), f(bw), f(sh), vizKinds[k])
		}
		if n > 0 {
			fmt.Fprintf(&b, `<text x="%s" y="%s" text-anchor="middle" class="s">%d</text>`, f(x+bw/2), f(y-4), n)
		}
		b.WriteString(`</g>`)
		if i%every == 0 {
			fmt.Fprintf(&b, `<text x="%s" y="176" text-anchor="middle" class="s m">%s</text>`, f(x+bw/2), esc(bk.Label))
		}
	}
	if ref >= 0 {
		x := left + ref*slot
		anchor, dx := "start", 4.0
		if x > float64(vizW)/2 {
			anchor, dx = "end", -4
		}
		fmt.Fprintf(&b, `<line x1="%s" x2="%s" y1="4" y2="%s" class="ref"/><text x="%s" y="12" text-anchor="%s" class="s">%s</text>`, f(x), f(x), f(bottom), f(x+dx), anchor, esc(refLbl))
	}
	fmt.Fprintf(&b, `<text x="%d" y="196" text-anchor="middle" class="s m">%s</text></svg>`, vizW/2, esc(caption))
	return template.HTML(b.String())
}

// grantsDueBuckets: 50, 100, 150… GNOT, widened to 100, 250, 500… when the
// largest grant would need more than 16 bars.
func grantsDueBuckets(rows []grantRow) []histBucket {
	var maxDue int64
	for _, r := range rows {
		maxDue = max(maxDue, r.Due)
	}
	if maxDue <= 0 {
		return nil
	}
	step := int64(50)
	for _, s := range []int64{50, 100, 250, 500, 1000, 2500, 5000, 10000, 25000, 50000, 100000} {
		step = s
		if (maxDue-1)/s+1 <= 16 {
			break
		}
	}
	n := int((maxDue-1)/step + 1)
	if n > 64 {
		n = 64
	}
	bs := make([]histBucket, n)
	for i := range bs {
		hi := int64(i+1) * step
		bs[i].Label = groupThousands(hi)
		if step != 50 {
			bs[i].Label = "≤" + bs[i].Label
		}
	}
	for _, r := range rows {
		if r.Due <= 0 {
			continue
		}
		i := min(int((r.Due-1)/step), n-1)
		bs[i].N[kindIndex(grantKind(r))]++
	}
	return bs
}

func vizDue(rows []grantRow) template.HTML {
	return vizHist("Addresses per grant due, GNOT, split new, top-up and settled", "grant due per address, GNOT", grantsDueBuckets(rows), -1, "")
}

// grantsCostBuckets: measured cost in GNOT buckets from 0, the step picked
// so at most 16 bars cover both the largest cost and the 50 GNOT minimum.
func grantsCostBuckets(rows []grantRow) (bs []histBucket, step int64) {
	if len(rows) == 0 {
		return nil, 0
	}
	var maxCost int64
	for _, r := range rows {
		maxCost = max(maxCost, r.CostUgnot)
	}
	maxG := maxCost / grants.Ugnot
	for _, s := range []int64{1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000} {
		step = s
		if max(maxG/s+1, 50/s+1) <= 16 {
			break
		}
	}
	n := int(max(maxG/step+1, 50/step+1))
	if n > 64 {
		n = 64
	}
	bs = make([]histBucket, n)
	for i := range bs {
		bs[i].Label = groupThousands(int64(i) * step)
	}
	for _, r := range rows {
		i := min(int(max(r.CostUgnot, 0)/grants.Ugnot/step), n-1)
		bs[i].N[kindIndex(grantKind(r))]++
	}
	return bs, step
}

func vizCost(rows []grantRow) template.HTML {
	bs, step := grantsCostBuckets(rows)
	ref := -1.0
	if step > 0 {
		ref = 50 / float64(step)
	}
	return vizHist("Addresses per measured publish cost, GNOT, with the 50 GNOT minimum grant marked", "measured publish cost, GNOT (bucket start)", bs, ref, "50 GNOT minimum")
}

// grantsTop: the rows paying most, largest first, at most n.
func grantsTop(rows []grantRow, n int) []grantRow {
	var out []grantRow
	for _, r := range rows {
		if r.Delta > 0 {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Delta != out[j].Delta {
			return out[i].Delta > out[j].Delta
		}
		return out[i].Addr < out[j].Addr
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func vizTop(rows []grantRow) template.HTML {
	top := grantsTop(rows, 10)
	label := fmt.Sprintf("Top %d addresses by amount to pay now, GNOT", len(top))
	if len(top) == 0 {
		return vizEmpty(label, "nothing to pay")
	}
	const rh = 34
	var b strings.Builder
	vizOpen(&b, rh*len(top), label)
	maxD := top[0].Delta
	for i, r := range top {
		name := grantsShortAddr(r.Addr)
		if len(r.Builds) > 0 {
			bn := []rune(r.Builds[0])
			if len(bn) > 26 {
				bn = append(bn[:25], '…')
			}
			name = string(bn) + " · " + name
		}
		y := i * rh
		w := math.Max(float64(vizW)*float64(r.Delta)/float64(maxD), 2)
		fmt.Fprintf(&b, `<g><title>%s %s: %s GNOT, %s</title><text x="0" y="%d">%s</text><text x="%d" y="%d" text-anchor="end">%s</text><rect x="0" y="%d" width="%s" height="9" rx="2" class="k-%s"/></g>`,
			esc(strings.Join(r.Builds, ", ")), esc(r.Addr), groupThousands(r.Delta), kindLabel(grantKind(r)),
			y+13, esc(name), vizW, y+13, groupThousands(r.Delta), y+19, f(w), grantKind(r))
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// vizDaily: GNOT received per UTC day from the grant senders, from the first
// day with a send in the last grantsDailyDays days through today.
func vizDaily(days []store.GrantDay, err error, today time.Time) template.HTML {
	label := fmt.Sprintf("GNOT received per day from the grant senders, last %d days", grantsDailyDays)
	if err != nil {
		return vizEmpty(label, "send index unavailable")
	}
	today = today.UTC().Truncate(24 * time.Hour)
	first := today.AddDate(0, 0, -(grantsDailyDays - 1))
	byDay := map[int]int64{}
	start := -1
	var maxU int64
	maxI := 0
	for _, d := range days {
		t, perr := time.Parse("2006-01-02", d.Day)
		if perr != nil || t.Before(first) || t.After(today) || d.Ugnot <= 0 {
			continue
		}
		i := int(t.Sub(first).Hours() / 24)
		byDay[i] += d.Ugnot
		if start < 0 || i < start {
			start = i
		}
	}
	if start < 0 {
		return vizEmpty(label, "no grant sends in the last 90 days")
	}
	for i, u := range byDay {
		if u > maxU || (u == maxU && i < maxI) {
			maxU, maxI = u, i
		}
	}
	n := grantsDailyDays - start
	const h, top, bottom = 150, 22.0, 116.0
	var b strings.Builder
	vizOpen(&b, h, label)
	slot := float64(vizW) / float64(n)
	bw := math.Min(math.Max(slot-1, 1), 24)
	fmt.Fprintf(&b, `<line x1="0" x2="%d" y1="%s" y2="%s" class="ax"/>`, vizW, f(bottom), f(bottom))
	day := func(i int) time.Time { return first.AddDate(0, 0, i) }
	for i := start; i < grantsDailyDays; i++ {
		u := byDay[i]
		if u <= 0 {
			continue
		}
		x := float64(i-start)*slot + (slot-bw)/2
		bh := math.Max(float64(u)/float64(maxU)*(bottom-top), 1)
		fmt.Fprintf(&b, `<rect x="%s" y="%s" width="%s" height="%s" class="k-settled"><title>%s: %s GNOT</title></rect>`, f(x), f(bottom-bh), f(bw), f(bh), day(i).Format("2006-01-02"), gnotString(u))
	}
	mx := float64(maxI-start)*slot + slot/2
	anchor := "middle"
	if mx < 90 {
		anchor = "start"
		mx = math.Max(mx-bw/2, 0)
	} else if mx > float64(vizW)-90 {
		anchor = "end"
		mx = math.Min(mx+bw/2, vizW)
	}
	fmt.Fprintf(&b, `<text x="%s" y="14" text-anchor="%s">%s · %s GNOT</text>`, f(mx), anchor, day(maxI).Format("2006-01-02"), gnotString(maxU))
	fmt.Fprintf(&b, `<text x="0" y="132" class="s m">%s</text><text x="%d" y="132" text-anchor="end" class="s m">%s</text>`, day(start).Format("01-02"), vizW, today.Format("01-02 (today)"))
	fmt.Fprintf(&b, `<text x="%d" y="146" text-anchor="middle" class="s m">GNOT per UTC day</text></svg>`, vizW/2)
	return template.HTML(b.String())
}
