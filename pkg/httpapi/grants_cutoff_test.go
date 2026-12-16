package httpapi

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gnoverse/gnoscope/pkg/grants"
)

// A cutoff on the sheet's Submitted (UTC) column keeps only the builds
// submitted before it, rides in the download links, and is part of the
// pinned list hash: a link pinned without it, or with another, is refused.
func TestGrantsCutoff(t *testing.T) {
	a, list := grantsListSetup(t)
	g := newGrantsFakeGoogle(t, list)
	a.grantsSheet = g.sheet(t, "")
	get := func(q string) *httptest.ResponseRecorder {
		grantsReadsReset()
		rec := httptest.NewRecorder()
		a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+q, nil))
		return rec
	}
	parsed, err := grants.ParseList([]byte(list))
	if err != nil {
		t.Fatal(err)
	}
	cut, _ := grants.ParseUTC("2026-12-14 10:30")
	pinned := grants.CutoffHash(parsed.Hash, cut)

	// Tavern Dice (grantA) was submitted 10:00, Namespaced Quest (grantB) 11:00.
	base := "?from=" + grantFrom + "&cutoff=" + url.QueryEscape("2026-12-14T10:30")
	page := get(base).Body.String()
	for _, want := range []string{
		`value="2026-12-14T10:30"`,
		"Cutoff: only builds submitted before 2026-12-14 10:30 UTC.</b> 1 passed builds kept, 5 left out.",
		"This script pays 1 address 50 GNOT from " + grantFrom + ".</b>",
		"builds submitted before 2026-12-14 10:30 UTC",
		pinned,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	m := grantsShLinkRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no script download link")
	}
	link := "?" + html.UnescapeString(m[1])
	if !strings.Contains(link, "cutoff=") || !strings.Contains(link, pinned) {
		t.Fatalf("link %q does not carry the cutoff and its hash", link)
	}
	sh := get(link)
	if sh.Code != 200 {
		t.Fatalf("download: %d %s", sh.Code, sh.Body)
	}
	body := sh.Body.String()
	if !strings.Contains(body, `LIST_SHA256="`+pinned+`"`) || !strings.Contains(body, grantA+" 50\n") || strings.Contains(body, grantB) {
		t.Errorf("script does not pay grantA alone under the cutoff hash:\n%s", body)
	}

	for _, tc := range []struct{ name, q, want string }{
		{"pin without the cutoff", strings.Replace(link, pinned, parsed.Hash, 1), "changed since the page was loaded"},
		{"cutoff moved", strings.Replace(link, "10%3A30", "11%3A30", 1), "changed since the page was loaded"},
		{"cutoff dropped", strings.Replace(link, "cutoff=2026-12-14T10%3A30", "", 1), "changed since the page was loaded"},
		{"unreadable cutoff", "?from=" + grantFrom + "&cutoff=tomorrow&list=sha:" + pinned + "&format=sh", "not a UTC date"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(link, "10%3A30") {
				t.Fatalf("link %q: cutoff not encoded as expected", link)
			}
			rec := get(tc.q)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("%s: %d %s", tc.q, rec.Code, rec.Body)
			}
		})
	}

	// A plain list has no submission column: a cutoff withholds the script.
	rec := grantsPost(t, a, map[string]string{"from": grantFrom, "list": grantA + "\n", "cutoff": "2026-12-16 01:00", "format": "sh"}, "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Submitted (UTC)") {
		t.Errorf("plain list with a cutoff: %d %s", rec.Code, rec.Body)
	}
}
