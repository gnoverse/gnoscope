package httpapi

import (
	"html"
	"net/http/httptest"
	"strings"
	"testing"
)

// The page's own links (download, CSV, reload, switch to topup) carry its
// query. html/template escaped a plain string after "?" as one value, so
// from=g1… became from%3dg1…: the download dropped from, mode and senders
// and fell back to the server defaults, or to no script without them.
func TestGrantsLinksKeepQuery(t *testing.T) {
	a, list := grantsListSetup(t)
	g := newGrantsFakeGoogle(t, list)
	a.grantsSheet = g.sheet(t, "")
	a.grantsFrom, a.grantsMode = "", "" // no server defaults to fall back on
	get := func(q string) *httptest.ResponseRecorder {
		grantsReadsReset()
		rec := httptest.NewRecorder()
		a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+q, nil))
		return rec
	}
	page := get("?from=" + grantFrom + "&mode=topup").Body.String()
	if strings.Contains(page, "from%3d") || strings.Contains(page, "from%3D") {
		t.Error("a link escapes the query as one value")
	}
	m := grantsShLinkRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no script download link")
	}
	link := "?" + html.UnescapeString(m[1])
	for _, want := range []string{"from=" + grantFrom, "mode=topup", "list=sha"} {
		if !strings.Contains(link, want) {
			t.Errorf("download link %q lacks %q", link, want)
		}
	}
	sh := get(link)
	if sh.Code != 200 || !strings.Contains(sh.Body.String(), `FROM="`+grantFrom+`"`) {
		t.Errorf("download: %d %s", sh.Code, sh.Body)
	}
	if !strings.Contains(page, `reload=1" rel="nofollow">Reload sheet`) || !strings.Contains(page, `href="?from=`+grantFrom+`&amp;mode=topup&amp;reload=1"`) {
		t.Error("the reload link drops the query")
	}
}
