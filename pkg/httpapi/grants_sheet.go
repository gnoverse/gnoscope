package httpapi

// The /grants review sheet, fetched from Google instead of uploaded.
//
// The sheet is "anyone with the link can view", so its URL is the only thing
// standing between it and the world: it comes from server config alone, and is
// never rendered, logged, or put in an error message. Every error built here
// says what went wrong without the URL, and errors from net/http (whose
// *url.Error carries the URL) are unwrapped before they leave this file.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/gnoverse/gnoscope/pkg/grants"
)

const (
	grantsSheetHost      = "docs.google.com"
	grantsSheetTimeout   = 20 * time.Second
	grantsSheetMaxBytes  = 8 << 20
	grantsSheetTTL       = 5 * time.Minute
	grantsSheetReloadMin = 30 * time.Second
)

// GrantsConfig is the /grants server config, read once at start (main.go,
// from GNOSCOPE_GRANTS_*). Every field is optional.
type GrantsConfig struct {
	// SheetURL: a docs.google.com spreadsheet URL, edit or export form. Never
	// rendered or logged.
	SheetURL string
	// From: the default sending gnokey address.
	From string
	// Mode: the default mode, grants.ModeNew or grants.ModeTopup.
	Mode string
}

var (
	grantsSheetIDRe  = regexp.MustCompile(`^/spreadsheets/d/([A-Za-z0-9_-]{10,200})(?:/.*)?$`)
	grantsSheetGidRe = regexp.MustCompile(`^[0-9]{1,12}$`)
)

// grantsSheetExportURL derives the CSV export URL of a Google Sheets URL:
// https only, host docs.google.com only, the gid from the query or the
// fragment (an edit URL carries it as #gid=N), 0 when absent. Its errors never
// quote the URL.
func grantsSheetExportURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", errors.New("not a URL")
	}
	if u.Scheme != "https" {
		return "", errors.New("not https")
	}
	if u.Host != grantsSheetHost || u.User != nil {
		return "", errors.New("host is not " + grantsSheetHost)
	}
	m := grantsSheetIDRe.FindStringSubmatch(u.Path)
	if m == nil {
		return "", errors.New("not a /spreadsheets/d/<id> path")
	}
	gid := u.Query().Get("gid")
	if gid == "" {
		for _, kv := range strings.Split(u.Fragment, "&") {
			if v, ok := strings.CutPrefix(kv, "gid="); ok {
				gid = v
				break
			}
		}
	}
	if gid == "" {
		gid = "0"
	}
	if !grantsSheetGidRe.MatchString(gid) {
		return "", errors.New("gid is not a number")
	}
	return "https://" + grantsSheetHost + "/spreadsheets/d/" + m[1] + "/export?format=csv&gid=" + gid, nil
}

// grantsSheetCopy is one fetched copy of the sheet.
type grantsSheetCopy struct {
	Data []byte
	At   time.Time
}

// grantsSheet fetches and caches the review sheet: grantsSheetTTL, one fetch
// in flight, the last good copy kept when a refresh fails.
type grantsSheet struct {
	url    string // export URL: never rendered or logged
	client *http.Client
	sf     singleflight.Group

	mu      sync.Mutex
	good    *grantsSheetCopy
	checked time.Time // last fetch attempt that finished, good or not
	lastErr string    // the last attempt's failure, "" when it succeeded
	errAt   time.Time
	reload  time.Time // last forced reload
}

func newGrantsSheet(exportURL string) *grantsSheet {
	return &grantsSheet{
		url: exportURL,
		client: &http.Client{
			Timeout: grantsSheetTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				// Google answers the export with a 307 to a per-request
				// *.googleusercontent.com host (measured 2026-12-15), so that
				// suffix is allowed; nothing else is.
				if !grantsSheetRedirectOK(req.URL) {
					return fmt.Errorf("redirected off https://%s (to host %q)", grantsSheetHost, req.URL.Hostname())
				}
				return nil
			},
		},
	}
}

// grantsSheetRedirectOK: a redirect of the export may only go to https on
// docs.google.com or a *.googleusercontent.com host, with no port and no user.
func grantsSheetRedirectOK(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	h := u.Hostname()
	return h == grantsSheetHost || strings.HasSuffix(h, ".googleusercontent.com")
}

// grantsSheetState is what the page shows about the sheet.
type grantsSheetState struct {
	Copy *grantsSheetCopy // nil: never fetched
	// Err: the last fetch failed. With Copy set, Copy is the last good one.
	Err   string
	ErrAt time.Time
	// ReloadWait: a forced reload was refused, the next is possible after it.
	ReloadWait time.Duration
}

// get returns the cached copy, fetching first when it is older than
// grantsSheetTTL, or when force and the last forced reload was more than
// grantsSheetReloadMin ago. A failed attempt also waits grantsSheetTTL before
// the next automatic one, so a Google outage is not a 20 s wait per page load.
func (s *grantsSheet) get(force bool) grantsSheetState {
	now := grantsNow()
	s.mu.Lock()
	var st grantsSheetState
	if force {
		if wait := grantsSheetReloadMin - now.Sub(s.reload); !s.reload.IsZero() && wait > 0 {
			force, st.ReloadWait = false, wait
		} else {
			s.reload = now
		}
	}
	stale := s.checked.IsZero() || now.Sub(s.checked) >= grantsSheetTTL
	s.mu.Unlock()
	if force || stale {
		_, _, _ = s.sf.Do("sheet", func() (any, error) {
			ctx, cancel := context.WithTimeout(context.Background(), grantsSheetTimeout)
			defer cancel()
			data, err := s.fetch(ctx)
			s.mu.Lock()
			defer s.mu.Unlock()
			s.checked = grantsNow()
			if err != nil {
				s.lastErr, s.errAt = err.Error(), s.checked
				log.Printf("grants: review sheet fetch failed: %v", err)
				return nil, nil
			}
			s.good = &grantsSheetCopy{Data: data, At: s.checked}
			s.lastErr = ""
			return nil, nil
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st.Copy, st.Err, st.ErrAt = s.good, s.lastErr, s.errAt
	return st
}

// fetch reads the export once. Errors never carry the URL.
func (s *grantsSheet) fetch(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return nil, errors.New("bad sheet URL")
	}
	req.Header.Set("Accept", "text/csv")
	resp, err := s.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drops the URL
		}
		if errors.Is(err, context.DeadlineExceeded) || (ue != nil && ue.Timeout()) {
			return nil, fmt.Errorf("no answer within %s", grantsSheetTimeout)
		}
		return nil, fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d (is the sheet still shared as anyone with the link can view?)", resp.StatusCode)
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "text/csv" {
		return nil, fmt.Errorf("answer is %q, not text/csv (a login page, or the sheet is no longer public)", resp.Header.Get("Content-Type"))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, grantsSheetMaxBytes+1))
	if err != nil {
		return nil, errors.New("reading the answer failed")
	}
	if len(b) > grantsSheetMaxBytes {
		return nil, fmt.Errorf("answer is over %d bytes", grantsSheetMaxBytes)
	}
	return b, nil
}

// SetGrants installs the /grants server config. An unusable value is logged
// (never the sheet URL) and ignored, so the page falls back to how it behaves
// without it.
func (a *API) SetGrants(c GrantsConfig) {
	if c.SheetURL != "" {
		if u, err := grantsSheetExportURL(c.SheetURL); err != nil {
			log.Printf("grants: GNOSCOPE_GRANTS_SHEET_URL ignored: %v", err)
		} else {
			a.grantsSheet = newGrantsSheet(u)
			log.Printf("grants: review sheet configured, loaded on page view")
		}
	}
	if c.From = strings.TrimSpace(c.From); c.From != "" {
		if grants.AddrRe.MatchString(c.From) && grants.ValidBech32(c.From) {
			a.grantsFrom = c.From
		} else {
			log.Printf("grants: GNOSCOPE_GRANTS_FROM ignored: not a gno address")
		}
	}
	if c.Mode = strings.TrimSpace(c.Mode); c.Mode != "" {
		if grants.ValidMode(c.Mode) {
			a.grantsMode = c.Mode
		} else {
			log.Printf("grants: GNOSCOPE_GRANTS_MODE %q ignored: neither %q nor %q", c.Mode, grants.ModeNew, grants.ModeTopup)
		}
	}
}

// grantsSheetPin is the list hash a GET download pins: list=sha:<hex>.
const grantsSheetPinPrefix = "sha:"
