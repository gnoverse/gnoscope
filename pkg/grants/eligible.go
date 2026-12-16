package grants

// Eligibility lists for batch 2 (announced 2026-12-15): only builds the
// screening sheet passed are paid, to the address that deployed them on the
// testnet, once per address.
//
// The list is either the sheet's CSV export or plain lines of addresses and
// package paths. It is operator input: it is parsed here, never fetched, and
// never logged.

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Caps on an eligibility list.
const (
	MaxListBytes = 2 << 20
	MaxListRows  = 5000
)

// StatusPassed is the only screening status that is paid.
const StatusPassed = "Passed to next round"

// Payment modes.
const (
	ModeNew   = "new"   // pay only eligible addresses that received nothing yet
	ModeTopup = "topup" // pay due minus received, rounded up to 50
)

// ValidMode reports whether m is a payment mode.
func ValidMode(m string) bool { return m == ModeNew || m == ModeTopup }

// Build is one eligible line of a list: a sheet row that passed screening, or
// one plain line.
type Build struct {
	Row   int    // 1-based line or CSV record number
	Name  string // build name, or the plain line itself
	Page  string // DoraHacks page, CSV only
	Paths []string
	Addrs []string // bech32 g1 addresses outside any path
	// BadAddrs: g1 strings that fail the bech32 checksum, never paid.
	BadAddrs []string
	// Submitted: the sheet's "Submitted (UTC)" cell, verbatim, CSV only.
	Submitted string
}

// List is a parsed eligibility list.
type List struct {
	CSV    bool
	Builds []Build
	// Status counts every data row by its Status cell, CSV only.
	Status map[string]int
	// Hash identifies the list: sha256 of the input with line endings
	// normalised, hex. The script pins it. With a cutoff it is
	// CutoffHash(SourceHash, Cutoff) instead, so the pin covers the cutoff.
	Hash string
	// HasSubmitted: the sheet has a "Submitted (UTC)" column, CSV only.
	HasSubmitted bool
	// Cutoff, when set (SubmittedBefore), left out Excluded: passed builds
	// submitted at or after it, or with no readable submission time.
	// SourceHash is then the input's sha256.
	Cutoff     time.Time
	Excluded   []Build
	SourceHash string
}

// sheet column names the parser reads.
const (
	colBuild  = "Build"
	colPage   = "DoraHacks page"
	colStatus = "Status"
	colDeploy = "Testnet deployment link"
	colPath   = "Realm or package path"
	colSite   = "Website or app"
	colSubmit = "Submitted (UTC)"
)

// pathCols are the cells paths and addresses are taken from.
var pathCols = []string{colDeploy, colPath, colSite}

var (
	// urlPathRe: any http(s) URL whose path starts with /r/ or /p/, a gnoweb
	// of any host (onyx.testnets.gno.land, latest.testnets..., gnoweb.onyx...).
	urlPathRe = regexp.MustCompile(`https?://[A-Za-z0-9.\-]+(?::\d+)?(/[rp]/[A-Za-z0-9_\-./]+)`)
	// barePathRe: gno.land/r/... or gno.land/p/... anywhere, which also covers
	// scheme-less hosts ending in gno.land.
	barePathRe = regexp.MustCompile(`gno\.land(/[rp]/[A-Za-z0-9_\-./]+)`)
	// addrRe finds g1 addresses as whole words.
	addrFindRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9])(g1[0-9a-z]{38})(?:$|[^A-Za-z0-9])`)
)

// ExtractPaths returns the gno.land/r and gno.land/p paths in free text, in
// order of first appearance, and the text with them blanked out (so an address
// used as a path namespace is not read as a separate address).
func ExtractPaths(s string) (paths []string, rest string) {
	seen := map[string]bool{}
	add := func(p string) {
		p = cleanPath(p)
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	rest = urlPathRe.ReplaceAllStringFunc(s, func(m string) string {
		add("gno.land" + urlPathRe.FindStringSubmatch(m)[1])
		return " "
	})
	rest = barePathRe.ReplaceAllStringFunc(rest, func(m string) string {
		add(m)
		return " "
	})
	return paths, rest
}

// cleanPath trims what a URL or prose leaves on a path: trailing dots and
// slashes, a .gno file, and needs at least a namespace and a name.
func cleanPath(p string) string {
	p = strings.TrimRight(p, "./-_")
	segs := strings.Split(p, "/")
	for len(segs) > 0 && (strings.HasSuffix(segs[len(segs)-1], ".gno") || strings.HasSuffix(segs[len(segs)-1], ".md") || strings.HasSuffix(segs[len(segs)-1], ".mod") || strings.HasSuffix(segs[len(segs)-1], ".toml")) {
		segs = segs[:len(segs)-1]
	}
	p = strings.TrimRight(strings.Join(segs, "/"), "./-_")
	if strings.Count(p, "/") < 3 { // gno.land/r/ns/name at least
		return ""
	}
	return p
}

// ExtractAddrs returns the g1 addresses in text, split into checksum-valid
// and invalid ones.
func ExtractAddrs(s string) (ok, bad []string) {
	seen := map[string]bool{}
	for _, m := range addrFindRe.FindAllStringSubmatch(s, -1) {
		a := m[1]
		if seen[a] {
			continue
		}
		seen[a] = true
		if ValidBech32(a) {
			ok = append(ok, a)
		} else {
			bad = append(bad, a)
		}
	}
	return ok, bad
}

// extract reads the paths and addresses out of a set of cells.
func extract(b *Build, cells ...string) {
	seenP, seenA := map[string]bool{}, map[string]bool{}
	for _, c := range cells {
		ps, rest := ExtractPaths(c)
		for _, p := range ps {
			if !seenP[p] {
				seenP[p] = true
				b.Paths = append(b.Paths, p)
			}
		}
		ok, bad := ExtractAddrs(rest)
		for _, a := range ok {
			if !seenA[a] {
				seenA[a] = true
				b.Addrs = append(b.Addrs, a)
			}
		}
		b.BadAddrs = append(b.BadAddrs, bad...)
	}
}

// ParseList parses an eligibility list: the screening sheet's CSV export
// when a header row (a row with Build and Status cells) appears in its first
// ten records, plain lines otherwise.
func ParseList(data []byte) (*List, error) {
	if len(data) > MaxListBytes {
		return nil, fmt.Errorf("the list is %d bytes, at most %d allowed", len(data), MaxListBytes)
	}
	norm := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	norm = bytes.TrimSpace(bytes.TrimPrefix(norm, []byte("\xef\xbb\xbf")))
	sum := sha256.Sum256(norm)
	l := &List{Hash: hex.EncodeToString(sum[:])}
	if len(norm) == 0 {
		return l, nil
	}
	if recs, hdr, ok := readSheet(norm); ok {
		l.CSV = true
		return l, l.fromSheet(recs, hdr)
	}
	if err := plainLooksLikeSheet(string(norm)); err != nil {
		return nil, err
	}
	lines := strings.Split(string(norm), "\n")
	if len(lines) > MaxListRows {
		return nil, fmt.Errorf("the list has %d lines, at most %d allowed", len(lines), MaxListRows)
	}
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		b := Build{Row: i + 1, Name: clip(line, 200)}
		extract(&b, line)
		l.Builds = append(l.Builds, b)
	}
	return l, nil
}

// sheetHeaderWindow is how many records may come before the header row.
const sheetHeaderWindow = 50

// plainLooksLikeSheet refuses plain lines that are really the screening sheet
// whose header was not found: read as plain lines, every row would be paid,
// whatever its Status. A tab, a screening status or a Build plus Status pair
// means a sheet, never a hand-written list.
func plainLooksLikeSheet(text string) error {
	const hint = "use File, Download, CSV from the screening sheet and upload that file"
	if strings.Contains(text, "\t") {
		return fmt.Errorf("the list holds tabs but no Build and Status header row was found: %s", hint)
	}
	lower := strings.ToLower(text)
	for _, st := range []string{StatusPassed, "Did not pass", "In review", "Not started"} {
		if strings.Contains(lower, strings.ToLower(st)) {
			return fmt.Errorf("the list names the screening status %q but no Build and Status header row was found: %s", st, hint)
		}
	}
	return nil
}

// readSheet reads the sheet, comma separated (the CSV export) or tab separated
// (a paste from the sheet), and finds its header row. ok false: not the sheet.
func readSheet(data []byte) (recs [][]string, hdr int, ok bool) {
	if recs, hdr, ok = readSheetSep(data, ','); ok {
		return recs, hdr, ok
	}
	return readSheetSep(data, '\t')
}

func readSheetSep(data []byte, sep rune) (recs [][]string, hdr int, ok bool) {
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = sep
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	hdr = -1
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, 0, false
		}
		recs = append(recs, rec)
		if hdr < 0 && len(recs) <= sheetHeaderWindow && hasCols(rec, colBuild, colStatus) {
			hdr = len(recs) - 1
		}
		if hdr < 0 && len(recs) > sheetHeaderWindow {
			return nil, 0, false
		}
		if len(recs) > MaxListRows+10 {
			break
		}
	}
	return recs, hdr, hdr >= 0
}

func hasCols(rec []string, names ...string) bool {
	for _, n := range names {
		found := false
		for _, c := range rec {
			found = found || strings.EqualFold(strings.TrimSpace(c), n)
		}
		if !found {
			return false
		}
	}
	return true
}

func (l *List) fromSheet(recs [][]string, hdr int) error {
	if n := len(recs) - hdr - 1; n > MaxListRows {
		return fmt.Errorf("the sheet has more than %d rows, at most %d allowed", MaxListRows, MaxListRows)
	}
	col := map[string]int{}
	for i, c := range recs[hdr] {
		c = strings.TrimSpace(c)
		for _, n := range []string{colBuild, colPage, colStatus, colDeploy, colPath, colSite, colSubmit} {
			if strings.EqualFold(c, n) {
				if _, dup := col[n]; !dup {
					col[n] = i
				}
			}
		}
	}
	if _, ok := col[colDeploy]; !ok {
		if _, ok := col[colPath]; !ok {
			return fmt.Errorf("the sheet header has neither %q nor %q", colDeploy, colPath)
		}
	}
	_, l.HasSubmitted = col[colSubmit]
	cell := func(rec []string, name string) string {
		i, ok := col[name]
		if !ok || i >= len(rec) {
			return ""
		}
		return strings.TrimSpace(rec[i])
	}
	l.Status = map[string]int{}
	for i, rec := range recs[hdr+1:] {
		if blank(rec) {
			continue
		}
		st := cell(rec, colStatus)
		switch st {
		case StatusPassed, "Not started", "In review", "Did not pass":
			l.Status[st]++
		default:
			l.Status["other"]++ // the "How to judge" help row, an empty status
		}
		if st != StatusPassed {
			continue
		}
		b := Build{Row: hdr + i + 2, Name: clip(cell(rec, colBuild), 200), Page: clip(cell(rec, colPage), 500), Submitted: clip(cell(rec, colSubmit), 40)}
		cells := make([]string, 0, len(pathCols))
		for _, c := range pathCols {
			cells = append(cells, cell(rec, c))
		}
		extract(&b, cells...)
		l.Builds = append(l.Builds, b)
	}
	return nil
}

// submittedLayouts are the forms a "Submitted (UTC)" cell or a cutoff is
// read in, all UTC: the sheet writes "2026-12-14 10:00", a browser's
// datetime-local field "2026-12-14T10:00".
var submittedLayouts = []string{
	"2006-01-02 15:04",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04",
	"2006-01-02T15:04:05",
	time.RFC3339,
	"2006-01-02",
}

// ParseUTC reads a sheet timestamp or a cutoff as UTC.
func ParseUTC(s string) (time.Time, bool) {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "UTC"))
	for _, l := range submittedLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// CutoffHash is the list hash with a cutoff: sha256 of the input's hash and
// the cutoff, hex. A different cutoff is a different list.
func CutoffHash(source string, cutoff time.Time) string {
	sum := sha256.Sum256([]byte(source + "\nsubmitted before " + cutoff.UTC().Format(time.RFC3339) + "\n"))
	return hex.EncodeToString(sum[:])
}

// SubmittedBefore keeps only the builds submitted before cutoff, by the
// sheet's "Submitted (UTC)" column; a build whose cell is empty or
// unreadable is left out too, since it cannot be shown to be before. It
// needs the sheet with that column, and repins Hash.
func (l *List) SubmittedBefore(cutoff time.Time) error {
	if !l.CSV || !l.HasSubmitted {
		return fmt.Errorf("a cutoff needs the screening sheet's %q column, and this list has none", colSubmit)
	}
	if !l.Cutoff.IsZero() {
		return errors.New("the list already has a cutoff")
	}
	kept := l.Builds[:0:0]
	for _, b := range l.Builds {
		if t, ok := ParseUTC(b.Submitted); ok && t.Before(cutoff) {
			kept = append(kept, b)
		} else {
			l.Excluded = append(l.Excluded, b)
		}
	}
	l.Builds = kept
	l.Cutoff = cutoff.UTC()
	l.SourceHash = l.Hash
	l.Hash = CutoffHash(l.SourceHash, l.Cutoff)
	return nil
}

func blank(rec []string) bool {
	for _, c := range rec {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Resolved is a list mapped onto the testnet's packages.
type Resolved struct {
	// Creators: every deployer the list names, with the builds naming it.
	Creators map[string][]string
	// Unmatched: builds none of whose paths or addresses is a testnet deployer.
	Unmatched []Build
}

// Resolve maps each build's paths to the address that deployed them
// (creatorOf, the packages table) and keeps its addresses that are deployers
// (isCreator). A path that is not a package itself maps through its longest
// package prefix of at least gno.land/r/ns/name, so a URL into a subpath or a
// file still finds its realm. The path's namespace is never used: the deployer
// is paid.
func (l *List) Resolve(creatorOf func(path string) (string, bool), isCreator func(addr string) bool) Resolved {
	res := Resolved{Creators: map[string][]string{}}
	for _, b := range l.Builds {
		got := map[string]bool{}
		for _, p := range b.Paths {
			if c, ok := lookupPrefix(p, creatorOf); ok {
				got[c] = true
			}
		}
		for _, a := range b.Addrs {
			if isCreator(a) {
				got[a] = true
			}
		}
		if len(got) == 0 {
			res.Unmatched = append(res.Unmatched, b)
			continue
		}
		name := b.Name
		if name == "" {
			name = fmt.Sprintf("row %d", b.Row)
		}
		for c := range got {
			res.Creators[c] = append(res.Creators[c], name)
		}
	}
	for c := range res.Creators {
		sort.Strings(res.Creators[c])
	}
	return res
}

func lookupPrefix(p string, creatorOf func(string) (string, bool)) (string, bool) {
	for strings.Count(p, "/") >= 3 {
		if c, ok := creatorOf(p); ok {
			return c, true
		}
		p = p[:strings.LastIndex(p, "/")]
	}
	return "", false
}

// ValidBech32 checks a g1 address's bech32 checksum.
func ValidBech32(addr string) bool {
	const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	if !AddrRe.MatchString(addr) {
		return false
	}
	hrp, data := addr[:1], addr[2:]
	values := make([]int, 0, len(hrp)*2+1+len(data))
	for _, c := range hrp {
		values = append(values, int(c)>>5)
	}
	values = append(values, 0)
	for _, c := range hrp {
		values = append(values, int(c)&31)
	}
	for _, c := range data {
		i := strings.IndexRune(charset, c)
		if i < 0 {
			return false
		}
		values = append(values, i)
	}
	gen := []int{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := 1
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ v
		for i := 0; i < 5; i++ {
			if (top>>i)&1 == 1 {
				chk ^= gen[i]
			}
		}
	}
	return chk == 1
}
