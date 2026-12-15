package httpapi

import (
	"context"
	"crypto/tls"
	"html"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// grantsFakeSheetID stands in for the real sheet's ID, which must never be in
// this repository.
const grantsFakeSheetID = "FAKEsheetID_0123456789-abc"

func TestGrantsSheetExportURL(t *testing.T) {
	want := "https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/export?format=csv&gid="
	for _, tc := range []struct {
		name, in, want string // want "": an error
	}{
		{"edit URL, gid in the fragment", "https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/edit#gid=1234", want + "1234"},
		{"edit URL, gid in query and fragment", "https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/edit?gid=7#gid=7", want + "7"},
		{"edit URL, no gid", "https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/edit?usp=sharing", want + "0"},
		{"bare id URL", "https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID, want + "0"},
		{"export URL", "https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/export?format=csv&gid=0", want + "0"},
		{"export URL, spaces around", "  https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/export?format=csv&gid=42\n", want + "42"},
		{"http", "http://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/edit", ""},
		{"wrong host", "https://sheets.example.com/spreadsheets/d/" + grantsFakeSheetID + "/edit", ""},
		{"lookalike host", "https://docs.google.com.example.com/spreadsheets/d/" + grantsFakeSheetID + "/edit", ""},
		{"host with port", "https://docs.google.com:8443/spreadsheets/d/" + grantsFakeSheetID + "/edit", ""},
		{"userinfo", "https://x@docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/edit", ""},
		{"a document, not a sheet", "https://docs.google.com/document/d/" + grantsFakeSheetID + "/edit", ""},
		{"gid not a number", "https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/edit#gid=1;x", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := grantsSheetExportURL(tc.in)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("= %q, want an error", got)
				}
				if strings.Contains(err.Error(), grantsFakeSheetID) {
					t.Errorf("error %q quotes the sheet id", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("= %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// grantsFakeGoogle is an https server standing in for docs.google.com: the
// sheet is fetched from the real export URL, dialled to the test server.
type grantsFakeGoogle struct {
	ts    *httptest.Server
	hits  atomic.Int64
	mu    sync.Mutex
	body  string
	ctype string
	code  int
	gate  chan struct{} // non-nil: every answer waits for it to close
}

func (g *grantsFakeGoogle) set(body, ctype string, code int) {
	g.mu.Lock()
	g.body, g.ctype, g.code = body, ctype, code
	g.mu.Unlock()
}

func newGrantsFakeGoogle(t *testing.T, body string) *grantsFakeGoogle {
	t.Helper()
	g := &grantsFakeGoogle{body: body, ctype: "text/csv", code: 200}
	g.ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.hits.Add(1)
		if g.gate != nil {
			<-g.gate
		}
		if r.URL.Path != "/spreadsheets/d/"+grantsFakeSheetID+"/export" || r.URL.Query().Get("format") != "csv" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("redirect") == "off" {
			http.Redirect(w, r, "https://evil.example.com/x", http.StatusTemporaryRedirect)
			return
		}
		g.mu.Lock()
		body, ctype, code := g.body, g.ctype, g.code
		g.mu.Unlock()
		w.Header().Set("Content-Type", ctype)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(g.ts.Close)
	return g
}

// sheet is a grantsSheet for the fake id whose transport reaches g.
func (g *grantsFakeGoogle) sheet(t *testing.T, query string) *grantsSheet {
	t.Helper()
	u, err := grantsSheetExportURL("https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/edit")
	if err != nil {
		t.Fatal(err)
	}
	s := newGrantsSheet(u + query)
	tr := g.ts.Client().Transport.(*http.Transport).Clone()
	addr := g.ts.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	tr.TLSClientConfig.ServerName = "example.com" // httptest's certificate
	tr.TLSClientConfig.MinVersion = tls.VersionTLS12
	s.client.Transport = tr
	return s
}

func TestGrantsSheetFetch(t *testing.T) {
	g := newGrantsFakeGoogle(t, "")
	for _, tc := range []struct {
		name, body, ctype string
		code              int
		query             string
		wantErr           string // "": success
	}{
		{"csv", "a,b\n", "text/csv; charset=utf-8", 200, "", ""},
		{"login page", "<html>", "text/html; charset=utf-8", 200, "", "not text/csv"},
		{"no content type", "a,b\n", "", 200, "", "not text/csv"},
		{"not shared", "", "text/html", 403, "", "HTTP 403"},
		{"over 8 MB", strings.Repeat("x", grantsSheetMaxBytes+1), "text/csv", 200, "", "over"},
		{"redirect off docs.google.com", "", "text/csv", 200, "&redirect=off", "redirected off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g.set(tc.body, tc.ctype, tc.code)
			b, err := g.sheet(t, tc.query).fetch(context.Background())
			if tc.wantErr == "" {
				if err != nil || string(b) != tc.body {
					t.Fatalf("= %q, %v; want %q", b, err, tc.body)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), grantsFakeSheetID) || strings.Contains(err.Error(), "docs.google.com/spreadsheets") {
				t.Errorf("error %q quotes the sheet URL", err)
			}
		})
	}
}

// grantsClock swaps grantsNow for a clock the test moves.
func grantsClock(t *testing.T) *time.Time {
	t.Helper()
	now := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
	prev := grantsNow
	grantsNow = func() time.Time { return now }
	t.Cleanup(func() { grantsNow = prev })
	return &now
}

func TestGrantsSheetCache(t *testing.T) {
	now := grantsClock(t)
	g := newGrantsFakeGoogle(t, "v1\n")
	s := g.sheet(t, "")
	step := func(name string, force bool, advance time.Duration, wantHits int64, wantBody, wantErr string, wantWait bool) {
		t.Helper()
		*now = now.Add(advance)
		st := s.get(force)
		if g.hits.Load() != wantHits {
			t.Errorf("%s: %d fetches, want %d", name, g.hits.Load(), wantHits)
		}
		if st.Copy == nil || string(st.Copy.Data) != wantBody {
			t.Errorf("%s: copy = %+v, want %q", name, st.Copy, wantBody)
		}
		if (wantErr == "") != (st.Err == "") || !strings.Contains(st.Err, wantErr) {
			t.Errorf("%s: err = %q, want %q", name, st.Err, wantErr)
		}
		if (st.ReloadWait > 0) != wantWait {
			t.Errorf("%s: reload wait = %s, want %v", name, st.ReloadWait, wantWait)
		}
	}
	step("first load fetches", false, 0, 1, "v1\n", "", false)
	g.set("v2\n", "text/csv", 200)
	step("inside 5 min: cached", false, 4*time.Minute, 1, "v1\n", "", false)
	step("after 5 min: refetched", false, time.Minute, 2, "v2\n", "", false)
	g.set("v3\n", "text/csv", 200)
	step("forced reload", true, time.Second, 3, "v3\n", "", false)
	step("second reload inside 30 s: refused", true, 10*time.Second, 3, "v3\n", "", true)
	g.set("<html>", "text/html", 200)
	step("reload after 30 s, Google fails: last good copy kept", true, 30*time.Second, 4, "v3\n", "not text/csv", false)
	step("failure is not retried every load", false, time.Minute, 4, "v3\n", "not text/csv", false)
	g.set("v4\n", "text/csv", 200)
	step("retried after 5 min, error cleared", false, 5*time.Minute, 5, "v4\n", "", false)

	// Single flight: concurrent loads of a stale cache fetch once.
	*now = now.Add(grantsSheetTTL)
	g.gate = make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); s.get(false) }()
	}
	for g.hits.Load() < 6 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let the others reach the flight
	close(g.gate)
	wg.Wait()
	if n := g.hits.Load(); n != 6 {
		t.Errorf("8 concurrent loads made %d fetches, want 1", n-5)
	}
}

var grantsShLinkRe = regexp.MustCompile(`href="\?([^"]*format=sh)"`)

// The script from the sheet fetched from Google is byte for byte the script
// from the same CSV uploaded, and a download pins the list the page showed.
func TestGrantsSheetMatchesUpload(t *testing.T) {
	a, list := grantsListSetup(t)
	upload := grantsPost(t, a, map[string]string{"from": grantFrom, "mode": "topup", "format": "sh"}, list)
	if upload.Code != 200 {
		t.Fatalf("upload: %d %s", upload.Code, upload.Body)
	}

	g := newGrantsFakeGoogle(t, list)
	a.grantsSheet = g.sheet(t, "")
	a.grantsFrom, a.grantsMode = grantFrom, "topup"

	get := func(q string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+q, nil))
		return rec
	}
	page := get("").Body.String()
	for _, want := range []string{
		"Loaded from the review sheet, fetched ", " UTC, 9 rows, 6 passed.", "reload=1", "Reload sheet",
		`value="` + grantFrom + `"`, `<option value="topup" selected`, "Eligibility list: mode topup",
		`Who is eligible: a build that passed the screening sheet (Status "Passed to next round")`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, grantsFakeSheetID) || strings.Contains(page, "spreadsheets/d/") {
		t.Error("page shows the sheet URL")
	}
	if strings.Contains(page, "Tavern Dice,https://dorahacks") {
		t.Error("the sheet's CSV is echoed into the form")
	}
	m := grantsShLinkRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("page has no script download link")
	}
	link := "?" + html.UnescapeString(m[1])
	if !strings.Contains(link, "list=sha%3a") && !strings.Contains(link, "list=sha:") {
		t.Fatalf("download link %q pins no list", link)
	}
	sheet := get(link)
	if sheet.Code != 200 {
		t.Fatalf("sheet download: %d %s", sheet.Code, sheet.Body)
	}
	if sheet.Body.String() != upload.Body.String() {
		t.Errorf("script from the sheet differs from the upload:\n%s\n---\n%s", sheet.Body, upload.Body)
	}
	pre := grantsPreRe.FindStringSubmatch(page)
	if pre == nil || html.UnescapeString(pre[1]) != sheet.Body.String() {
		t.Error("script on the page differs from the download")
	}
	if csv := get(strings.Replace(link, "format=sh", "format=csv", 1)); csv.Code != 200 {
		t.Errorf("csv download: %d %s", csv.Code, csv.Body)
	}

	// An upload still overrides the sheet.
	if p := grantsPost(t, a, map[string]string{"from": grantFrom}, "gno.land/r/dice/game\n").Body.String(); strings.Contains(p, "Loaded from the review sheet") || !strings.Contains(p, "overrides the review sheet") {
		t.Error("an upload does not override the sheet")
	}

	// The sheet changes on Google and the cache refreshes: the old link is
	// refused, never served from the new list.
	g.set(strings.Replace(list, "Passed to next round", "Did not pass", 1), "text/csv", 200)
	if rec := get("?reload=1"); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	for _, tc := range []struct{ name, q, want string }{
		{"stale pin", link, "changed since the page was loaded"},
		{"stale pin, csv", strings.Replace(link, "format=sh", "format=csv", 1), "changed since the page was loaded"},
		{"no pin", "?from=" + grantFrom + "&format=sh", "must name the list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := get(tc.q)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("= %d %q, want 409 %q", rec.Code, rec.Body, tc.want)
			}
		})
	}
}

// A pin with no sheet configured is refused: serving it would pay every
// creator.
func TestGrantsSheetPinWithoutSheet(t *testing.T) {
	a, _ := grantsListSetup(t)
	rec := httptest.NewRecorder()
	a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?from="+grantFrom+"&list=sha:00&format=sh", nil))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not the list loaded") {
		t.Errorf("= %d %q, want 409", rec.Code, rec.Body)
	}
}

// Google unreachable and no copy yet: no script and no CSV, never a fallback
// to every creator.
func TestGrantsSheetUnavailable(t *testing.T) {
	a, _ := grantsListSetup(t)
	g := newGrantsFakeGoogle(t, "")
	g.set("<html>login</html>", "text/html", 200)
	a.grantsSheet = g.sheet(t, "")
	rec := httptest.NewRecorder()
	a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?from="+grantFrom, nil))
	page := rec.Body.String()
	if !strings.Contains(page, "Review sheet fetch failed") || strings.Contains(page, `<pre id="script">`) {
		t.Errorf("page does not withhold the script on a failed sheet:\n%s", page)
	}
	rec = httptest.NewRecorder()
	a.HandleGrants(rec, httptest.NewRequest("GET", GrantsPath+"?from="+grantFrom+"&format=csv", nil))
	if rec.Code != http.StatusConflict {
		t.Errorf("csv = %d, want 409", rec.Code)
	}
}

func TestGrantsSetConfig(t *testing.T) {
	for _, tc := range []struct {
		name       string
		in         GrantsConfig
		sheet      bool
		from, mode string
	}{
		{"empty", GrantsConfig{}, false, "", ""},
		{"all", GrantsConfig{SheetURL: "https://docs.google.com/spreadsheets/d/" + grantsFakeSheetID + "/edit#gid=0", From: grantFrom, Mode: "new"}, true, grantFrom, "new"},
		{"http sheet, bad from, bad mode", GrantsConfig{SheetURL: "http://docs.google.com/spreadsheets/d/" + grantsFakeSheetID, From: "g1nope", Mode: "all"}, false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &API{}
			a.SetGrants(tc.in)
			if (a.grantsSheet != nil) != tc.sheet || a.grantsFrom != tc.from || a.grantsMode != tc.mode {
				t.Errorf("sheet %v from %q mode %q", a.grantsSheet != nil, a.grantsFrom, a.grantsMode)
			}
		})
	}
}

func TestGrantsSheetRedirectOK(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"https://docs.google.com/spreadsheets/d/x/export?format=csv", true},
		{"https://doc-00-0k-sheets.googleusercontent.com/export/a/b/1/2/*/x?format=csv&gid=0", true},
		{"http://doc-00-0k-sheets.googleusercontent.com/export/x", false},
		{"https://googleusercontent.com.evil.example/x", false},
		{"https://evilgoogleusercontent.com/x", false},
		{"https://doc.googleusercontent.com:8443/x", false},
		{"https://u:p@doc.googleusercontent.com/x", false},
		{"https://evil.example.com/x", false},
	} {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := grantsSheetRedirectOK(u); got != tc.want {
			t.Errorf("grantsSheetRedirectOK(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}
