// Package grants holds the arithmetic behind the hidden /grants page: which of
// a creator's packages count, what a grant is, and the bash script that pays
// the next batch with gnokey.
//
// The rule was set on a call on 2026-12-11 for the Gnome Tavern gas grants:
// one grant per address, the smallest multiple of 50 GNOT above the summed
// deploy cost, 50 minimum, and later needs paid as the difference in steps of
// 50. The script reproduces the one the first batch was sent with.
package grants

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Step is the grant granularity and minimum, in GNOT.
const Step = 50

// Ugnot per GNOT.
const Ugnot = 1_000_000

// BatchSize is the number of MsgSend per transaction.
const BatchSize = 100

// MarginGnot stays on the sending account on top of grants and fees.
const MarginGnot = 1

// Memo is carried by every grant transaction.
const Memo = "Gnome Tavern gas grant"

// AddrRe matches a gno address.
var AddrRe = regexp.MustCompile(`^g1[02-9ac-hj-np-z]{38}$`)

var hexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// versionRe finds a trailing version: a whole `/vN` segment, or a `vN`,
// `_vN` or `-vN` suffix on the last segment.
var versionRe = regexp.MustCompile(`^(.*?)(/|[_-]?)v(\d+)$`)

// SplitVersion returns the path without its trailing version and the version,
// -1 when there is none. `gno.land/r/a/x/v2` and `gno.land/r/a/xv2` both group
// under their unversioned base, so the highest one is the one that counts.
func SplitVersion(path string) (base string, version int) {
	m := versionRe.FindStringSubmatch(path)
	if m == nil || m[1] == "" || strings.HasSuffix(m[1], "/") {
		return path, -1
	}
	n, err := strconv.Atoi(m[3])
	if err != nil {
		return path, -1
	}
	return m[1], n
}

// Pkg is one published package as the page sees it.
type Pkg struct {
	Path    string
	Creator string
	Height  int64
	IsRealm bool
}

// Latest keeps, per creator and unversioned base, the highest version; a tie
// goes to the later height. Input order does not matter; output keeps the
// input order of the survivors.
func Latest(pkgs []Pkg) []Pkg {
	type key struct{ creator, base string }
	best := map[key]int{}
	for i, p := range pkgs {
		base, v := SplitVersion(p.Path)
		k := key{p.Creator, base}
		j, ok := best[k]
		if !ok {
			best[k] = i
			continue
		}
		_, bv := SplitVersion(pkgs[j].Path)
		if v > bv || (v == bv && p.Height > pkgs[j].Height) {
			best[k] = i
		}
	}
	keep := make(map[int]bool, len(best))
	for _, i := range best {
		keep[i] = true
	}
	out := make([]Pkg, 0, len(best))
	for i, p := range pkgs {
		if keep[i] {
			out = append(out, p)
		}
	}
	return out
}

// Due is the grant an address is owed for a cost in ugnot, in GNOT:
// max(50, ceil(cost/50 GNOT)*50).
func Due(costUgnot int64) int64 {
	step := int64(Step * Ugnot)
	n := (costUgnot + step - 1) / step
	if n < 1 {
		n = 1
	}
	return n * Step
}

// Delta is what is still owed, in GNOT: due minus received, rounded up to a
// multiple of 50 when positive, zero otherwise.
func Delta(dueGnot, receivedUgnot int64) int64 {
	owed := dueGnot*Ugnot - receivedUgnot
	if owed <= 0 {
		return 0
	}
	step := int64(Step * Ugnot)
	return (owed + step - 1) / step * Step
}

// Gas is the gas wanted for a transaction of n MsgSend, measured by
// simulation on gnoland-1 (2026-12-11): about 930,000 plus 309,000 per send,
// with 15% headroom.
func Gas(n int) int64 { return (930_000 + 309_000*int64(n)) * 115 / 100 }

// Fee is the fee in ugnot for a gas amount: 1.5x the chain's 1 ugnot per
// 1,000 gas, plus one so integer division never undershoots. Same integer
// expression the script evaluates.
func Fee(gas int64) int64 { return gas*15/10000 + 1 }

// Payment is one line of the script.
type Payment struct {
	Addr string
	Gnot int64
}

// Plan is everything the script states up front.
type Plan struct {
	From     string // the gnokey account that signs
	Funder   string // where From is funded from, informational
	Payments []Payment
	Remote   string
	Chain    string
	// Sequence is From's account sequence on the pay chain when the page
	// counted what From had sent. The script refuses to start a fresh run
	// unless the chain still says so: anything From signed since is unknown
	// to this list, and may be a batch of it that landed late.
	Sequence int64
	// Mode is ModeNew or ModeTopup, ListHash the sha256 of the eligibility
	// list ("" without one). Both are pinned in the script and in its state
	// directory key, so a script of one mode or list is never resumed as, or
	// mistaken for, another.
	Mode     string
	ListHash string
}

// listPin is ListHash as the script states it.
func (p Plan) listPin() string {
	if p.ListHash == "" {
		return "none"
	}
	return p.ListHash
}

// Totals returns grants in GNOT, the batch sizes and fees in ugnot.
func (p Plan) Totals() (total int64, batches []int, feeUgnot int64) {
	for _, x := range p.Payments {
		total += x.Gnot
	}
	for i := 0; i < len(p.Payments); i += BatchSize {
		n := min(BatchSize, len(p.Payments)-i)
		batches = append(batches, n)
		feeUgnot += Fee(Gas(n))
	}
	return total, batches, feeUgnot
}

// FundGnot is what to send to From before running: grants plus fees plus the
// margin, rounded up to a whole GNOT.
func (p Plan) FundGnot() int64 {
	total, _, fee := p.Totals()
	return total + (fee+Ugnot-1)/Ugnot + MarginGnot
}

// ListID names a payment list, so its state directory is its own: a rerun of
// the same script skips what it already sent, and the next batch, a different
// list, starts clean instead of finding the last one's done markers. The
// pinned sequence is part of it, so markers are only ever read against the
// sequence they were counted from.
func (p Plan) ListID() string {
	h := sha256.New()
	fmt.Fprintf(h, "sequence %d\n", p.Sequence)
	fmt.Fprintf(h, "mode %s\n", p.Mode)
	fmt.Fprintf(h, "list %s\n", p.listPin())
	for _, x := range p.Payments {
		fmt.Fprintf(h, "%s %d\n", x.Addr, x.Gnot)
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// Script renders the bash script. Addresses are validated here and anything
// that is not a gno address is refused: the output is pasted into a shell.
func Script(p Plan) (string, error) {
	if !AddrRe.MatchString(p.From) {
		return "", fmt.Errorf("sending address %q is not a gno address", p.From)
	}
	if p.Funder != "" && !AddrRe.MatchString(p.Funder) {
		return "", fmt.Errorf("funding address %q is not a gno address", p.Funder)
	}
	if len(p.Payments) == 0 {
		return "", fmt.Errorf("nothing to pay")
	}
	if !ValidMode(p.Mode) {
		return "", fmt.Errorf("mode %q is neither %q nor %q", p.Mode, ModeNew, ModeTopup)
	}
	if p.ListHash != "" && !hexRe.MatchString(p.ListHash) {
		return "", fmt.Errorf("list hash %q is not a sha256", p.ListHash)
	}
	if p.Sequence < 0 {
		return "", fmt.Errorf("sequence %d of %s is not a sequence", p.Sequence, p.From)
	}
	for _, x := range p.Payments {
		if !AddrRe.MatchString(x.Addr) || x.Gnot <= 0 {
			return "", fmt.Errorf("bad payment %q %d", x.Addr, x.Gnot)
		}
	}
	remote, chain := p.Remote, p.Chain
	if remote == "" {
		remote = "https://rpc.gno.land:443"
	}
	if chain == "" {
		chain = "gnoland-1"
	}
	funder := p.Funder
	if funder == "" {
		funder = "the Adena wallet"
	}
	total, batches, fee := p.Totals()
	var list strings.Builder
	for _, x := range p.Payments {
		fmt.Fprintf(&list, "%s %d\n", x.Addr, x.Gnot)
	}
	r := strings.NewReplacer(
		"@N@", strconv.Itoa(len(p.Payments)),
		"@TOTAL@", strconv.FormatInt(total, 10),
		"@FROM@", p.From,
		"@FUNDER@", funder,
		"@REMOTE@", remote,
		"@CHAIN@", chain,
		"@BATCH@", strconv.Itoa(BatchSize),
		"@NEED@", strconv.FormatInt(total*Ugnot+fee, 10),
		"@TXS@", strconv.Itoa(len(batches)),
		"@FUND@", strconv.FormatInt(p.FundGnot(), 10),
		"@LISTID@", p.ListID(),
		"@SEQ@", strconv.FormatInt(p.Sequence, 10),
		"@MODE@", p.Mode,
		"@MODEDOC@", modeDoc[p.Mode],
		"@LISTSHA@", p.listPin(),
		"@MEMO@", Memo,
		"@LIST@", list.String(),
	)
	return r.Replace(scriptTemplate), nil
}

var modeDoc = map[string]string{
	ModeNew:   "new: first grants only, to eligible addresses that received nothing yet",
	ModeTopup: "topup: what each address is still owed, due minus received",
}

// scriptTemplate is the first batch's script (ref test2.sh, rendered from
// the artifact's generator) with three changes: the payments are deltas, the
// state directory is keyed by the list as well as the sender, and a batch is
// marked pending-$b with its signing sequence before broadcast, so a rerun
// after a broadcast that timed out but landed marks it done from the chain's
// sequence instead of paying it again.
const scriptTemplate = `#!/usr/bin/env bash
# Gnome Tavern gas grants, next batch.
# Mode @MODEDOC@.
# Eligibility list sha256: @LISTSHA@
# @N@ payments, @TOTAL@ GNOT, @TXS@ transactions, from @FROM@ on @CHAIN@,
# funded from @FUNDER@: send @FUND@ GNOT to @FROM@ first.
# A grant is the smallest multiple of 50 GNOT above the summed measured deploy cost of the
# address's working realms, 50 minimum. Mode topup pays the difference with what was
# already received, in steps of 50; mode new pays the whole grant, only to addresses
# that received nothing.
set -euo pipefail
MODE="@MODE@"
LIST_SHA256="@LISTSHA@"
echo "Mode $MODE, eligibility list $LIST_SHA256: @N@ payments, @TOTAL@ GNOT."
KEY="${KEY:?set KEY to the gnokey key name}"
FROM="@FROM@"
REMOTE="@REMOTE@"
CHAIN="@CHAIN@"
BATCH=@BATCH@
NEED_UGNOT=@NEED@
STATE="${HOME}/.gnome-tavern-grants/${FROM}/${MODE}-@LISTID@"
mkdir -p "$STATE"
# One run at a time per key, for the whole run: two runs (this list twice, or
# two lists of $FROM) would read the same sequence and markers, and each sign
# and pay. flock where it exists (Linux); else a lock dir, which a killed run
# leaves behind.
LOCK="${HOME}/.gnome-tavern-grants/${FROM}/.lock"
if command -v flock >/dev/null 2>&1; then
  exec 9>"$LOCK"
  flock -n 9 || { echo "Another run for $FROM holds $LOCK. Wait for it to finish; nothing sent." >&2; exit 1; }
else
  if ! mkdir "$LOCK.d" 2>/dev/null; then
    echo "Another run for $FROM is in progress: $LOCK.d exists. If no other run is going (a run was killed), it is stale: remove it with  rmdir '$LOCK.d'  and run again. Nothing sent." >&2
    exit 1
  fi
  trap 'rmdir "$LOCK.d" 2>/dev/null || true' EXIT
fi
cat > "$STATE/list.txt" <<'LIST'
@LIST@LIST

addr="$(gnokey list | awk -v k="$KEY" '$2 == k { for (i = 1; i <= NF; i++) if ($i ~ /^g1/) print $i }' | head -1)"
if [ "$addr" != "$FROM" ]; then echo "Key '$KEY' is '$addr', expected $FROM." >&2; exit 1; fi

acct="$(gnokey query "auth/accounts/$FROM" -remote "$REMOTE")"
num="$(printf '%s' "$acct" | grep -o '"account_number": *"[0-9]*"' | grep -o '[0-9][0-9]*' | head -1)"
seq="$(printf '%s' "$acct" | grep -o '"sequence": *"[0-9]*"' | grep -o '[0-9][0-9]*' | head -1)"
case "$num" in ''|*[!0-9]*) echo "Could not read the account number of $FROM: '$num'." >&2; exit 1;; esac
case "$seq" in ''|*[!0-9]*) echo "Could not read the sequence of $FROM: '$seq'. A pending batch is checked against it, so nothing is sent without it." >&2; exit 1;; esac
echo "Account number $num, sequence $seq."

# The page counted what $FROM had sent at sequence SEQ0. Anything signed since
# (a late batch of an earlier list, this list from another machine) is not in
# this list's amounts and may be paid again: refuse before signing anything.
# A run of this script moves the sequence by one per batch it signed, so with
# markers here it is SEQ0 plus the done batches, plus at most the pending one.
# A pending marker next to a done one for the same batch (a run killed between
# writing done and removing pending) is stale: that batch is counted once, as
# done. Counted as pending too, it would widen the window by one and let a
# sequence moved by another list through.
for p in "$STATE"/pending-*; do
  [ -e "$p" ] || continue
  if [ -e "$STATE/done-${p##*/pending-}" ]; then echo "Removing stale $p: ${p##*/pending-} is done."; rm -f "$p"; fi
done
SEQ0=@SEQ@
ndone="$(ls "$STATE" | grep -c '^done-' || true)"
npend="$(ls "$STATE" | grep -c '^pending-' || true)"
lo=$(( SEQ0 + ndone )); hi=$(( SEQ0 + ndone + npend ))
if [ "$seq" -lt "$lo" ] || [ "$seq" -gt "$hi" ]; then
  if [ "$lo" -eq "$hi" ]; then want="$lo"; else want="$lo to $hi"; fi
  echo "This script is stale, reload the page: $FROM is at sequence $seq, this script expects $want ($ndone done, $npend pending batches here). Something was signed by $FROM that this list does not account for; nothing sent." >&2
  exit 1
fi

balance() { gnokey query "bank/balances/$FROM" -remote "$REMOTE" | grep -o '[0-9][0-9]*ugnot' | head -1 | tr -d 'ugnot'; }
have="$(balance)"; have="${have:-0}"
n="$(grep -c . "$STATE/list.txt")"
total="$(awk '{ s += $2 } END { print s }' "$STATE/list.txt")"
echo "Balance of $FROM: $(( have / 1000000 )) GNOT. Needed for grants and fees: $(( NEED_UGNOT / 1000000 + 1 )) GNOT."
if ls "$STATE"/done-* >/dev/null 2>&1 || ls "$STATE"/pending-* >/dev/null 2>&1; then echo "Earlier run found: $(ls "$STATE" | grep -c '^done-') finished, $(ls "$STATE" | grep -c '^pending-') pending batches; finished ones are skipped, pending ones checked against the chain."
elif [ "$have" -lt "$NEED_UGNOT" ]; then echo "Not enough GNOT yet: send @FUND@ GNOT to $FROM first." >&2; exit 1; fi
echo "About to send $total GNOT in $n payments, in batches of $BATCH."
read -r -p "Type yes to continue: " ok
[ "$ok" = "yes" ] || { echo "Stopped, nothing sent."; exit 1; }

rm -f "$STATE"/batch-??
split -l "$BATCH" -d "$STATE/list.txt" "$STATE/batch-"
for f in "$STATE"/batch-??; do
  b="$(basename "$f")"
  if [ -e "$STATE/done-$b" ]; then echo "$b already sent: $(cat "$STATE/done-$b")"; continue; fi
  # pending-$b holds the sequence $b was signed with, written before its
  # broadcast. A broadcast can time out while the tx still commits. If the
  # account is still at that sequence, nothing signed with it landed: re-sign
  # $b with the same sequence, so at most one of the two copies can commit.
  # If the account moved past it, some tx with that sequence landed, but not
  # necessarily $b: a late batch of another list, or of an earlier run, can
  # take the same sequence. Never infer "landed" from that; stop and let the
  # page decide from the chain's indexed sends.
  if [ -e "$STATE/pending-$b" ]; then
    psent="$(cat "$STATE/pending-$b")"
    case "$psent" in ''|*[!0-9]*) echo "$STATE/pending-$b is not a sequence number: '$psent'. Check $FROM by hand." >&2; exit 1;; esac
    if [ "$seq" -ne "$psent" ]; then
      echo "$b was broadcast earlier with sequence $psent and $FROM is now at sequence $seq. $b may or may not have landed: another transaction can have taken that sequence. Nothing sent. Reload /grants: the page checks the chain and builds a new list from what was actually paid. Discard this script." >&2
      exit 1
    fi
    echo "$b: broadcast earlier with sequence $psent did not land (account still at $seq), signing it again with the same sequence."
  fi
  count="$(grep -c . "$f")"
  gas=$(( (930000 + 309000 * count) * 115 / 100 ))
  fee=$(( gas * 15 / 10000 + 1 ))
  awk -v from="$FROM" -v gas="$gas" -v fee="$fee" '
    BEGIN { printf "{\"msg\":[" }
    { printf "%s{\"@type\":\"/bank.MsgSend\",\"from_address\":\"%s\",\"to_address\":\"%s\",\"amount\":\"%d000000ugnot\"}", (NR > 1 ? "," : ""), from, $1, $2 }
    END { printf "],\"fee\":{\"gas_wanted\":\"%d\",\"gas_fee\":\"%dugnot\"},\"signatures\":null,\"memo\":\"@MEMO@\"}\n", gas, fee }
  ' "$f" > "$f.json"
  echo "$b: $count payments, gas $gas, fee $fee ugnot, sequence $seq."
  gnokey sign -tx-path "$f.json" -chainid "$CHAIN" -account-number "$num" -account-sequence "$seq" "$KEY"
  # The dry-run simulates without checking signatures or the sequence: it
  # catches a bad gas or fee estimate, and proves nothing about whether this
  # tx can land or has landed. Only the chain's account sequence counts.
  gnokey broadcast -dry-run -remote "$REMOTE" "$f.json" || { echo "$b: simulation failed (gas or fee), nothing broadcast." >&2; exit 1; }
  echo "$seq" > "$STATE/pending-$b"
  out="$(gnokey broadcast -remote "$REMOTE" "$f.json")"
  echo "$out"
  hash="$(printf '%s' "$out" | awk '/TX HASH/ { print $3 }')"
  echo "${hash:-broadcast, hash not printed}" > "$STATE/done-$b"
  rm -f "$STATE/pending-$b"
  seq=$(( seq + 1 ))
done
echo "Done. Transactions:"; for d in "$STATE"/done-*; do echo "  $(basename "$d"): $(cat "$d")"; done
echo "Balance left on $FROM: $(( $(balance) / 1000000 )) GNOT."
`
