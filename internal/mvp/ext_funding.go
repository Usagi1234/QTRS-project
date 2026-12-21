package mvp

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"qtrs/internal/demo"
	"qtrs/internal/market"
	"strconv"
	"strings"
	"time"
)

// Digest of the accepted text, bound by the immutable receipt. Never a weight.
// Successor policy QTRS-FUNDING-CONSERVATIVE-002 (RH01): it incorporates the
// previous text 2df8959ca47329201b55ec37610a8e79830d154148d0c167f3dc0b4bfda7b78a
// by reference and additionally accepts the narrow telemetry-missing branch.
// The previous digest is NOT evidence of accepting the new behaviour, so a run
// that still pins it is refused here and needs a fresh receipt of its own.
const fundingAcceptance = "d3fe94bb9dae7a5a0abe8bd55b9edde06541f4230e1d0b7e8580f67f5ad71666"

func (g *RunGuard) validFundingAcceptance() bool {
	if g.FundingAcceptance == "" {
		return g.FundingSource == "" && g.FundingDependencies == "" && g.FundingEgress == ""
	}
	if !evidenceFile(g.FundingSource) || !evidenceFile(g.FundingDependencies) || !evidenceFile(g.FundingEgress) {
		return false
	}
	if g.FundingAcceptance != fundingAcceptance || !evidenceFile(fundingAcceptance) {
		return false
	}
	for k := range g.Weights {
		if strings.Contains(k, demo.PathFundingRate) {
			return false
		}
	}
	_, ok := g.Weights[demo.DemoHost+" GET "+demo.PathFundingInfo+" all"]
	return ok
}

func fundingScope(host, method, path string, q url.Values, g *RunGuard) bool {
	if g == nil || g.FundingAcceptance != "" && g.FundingAcceptance != fundingAcceptance || method != "GET" {
		return false
	}
	for _, v := range q {
		if len(v) != 1 {
			return false
		}
	}
	if path == demo.PathFundingInfo {
		return host == demo.DemoHost && len(q) == 0
	}
	if path != demo.PathFundingRate || q.Get("symbol") != "XAUUSDT" {
		return false
	}
	if host == demo.DemoHost {
		return len(q) == 2 && q.Get("limit") == "64"
	}
	a, e := strconv.ParseInt(q.Get("startTime"), 10, 64)
	z, f := strconv.ParseInt(q.Get("endTime"), 10, 64)
	return host == market.PublicHost && len(q) == 4 && q.Get("limit") == "24" && e == nil && f == nil && a > 0 && z-a == 86400000 && z > a && strconv.FormatInt(a, 10) == q.Get("startTime") && strconv.FormatInt(z, 10) == q.Get("endTime")
}

func (b *trialBook) steady() time.Time {
	if b.mono != nil {
		return b.mono()
	}
	return time.Now()
}

// fundingSlotEvent reports whether a record consumes one of the ten funding
// reads retained per five minutes. A completion with UNKNOWN telemetry consumes
// one exactly as a valid read does, so an unreadable response can never buy
// extra headroom, and a restart or a second handle cannot age it out early.
func fundingSlotEvent(e trialEvent) bool {
	return e.Kind == "observed" && e.Algo || e.Kind == "telemetry-missing"
}

// Replayed completions get a new conservative monotonic lower bound on
// elapsed time. A restart can extend retention, never shorten it.
func (b *trialBook) slots(now time.Time) int {
	n := 0
	for i, t := range b.seenFunding {
		if now.Sub(time.Unix(0, b.history[i].Number)) <= 300*time.Second || b.steady().Sub(t) <= 300*time.Second {
			n++
		}
	}
	return n
}

// Every reservation is completed by exactly ONE durable record: an observation
// with valid telemetry, or - for the narrow RH01 route only - a completion whose
// telemetry is UNKNOWN. A reservation with neither is still in flight, so a
// crash before the completion keeps the book blocked rather than free.
func (b *trialBook) inFlight() bool {
	return b.counts["dispatch"]+b.counts["funding-unknown"] != b.counts["observed"]+b.counts["telemetry-missing"]
}
func (b *trialBook) clockOK(now time.Time) bool {
	for i := len(b.history) - 1; i >= 0; i-- {
		e := b.history[i]
		if e.Kind == "observed" || e.Kind == "dispatch" || e.Kind == "funding-unknown" || e.Kind == "telemetry-missing" {
			if now.UnixNano() < e.Number {
				return false
			}
			break
		}
	}
	now = now.UTC()
	m := b.steady()
	if b.clockAnchor.IsZero() {
		b.clockAnchor = m
		b.wallAnchor = now
	}
	return (now.Sub(b.wallAnchor) - m.Sub(b.clockAnchor)).Abs() < time.Second
}
func (b *trialBook) fundingReadyLocked() bool {
	if b.inFlight() {
		return false
	}
	if b.guard.FundingAcceptance == "" {
		return true
	}
	// Keep three reads for active management and three for recovery.
	return b.guard.FundingAcceptance == fundingAcceptance && !b.inFlight() && b.clockOK(b.now()) && b.slots(b.now()) <= 4
}
func (b *trialBook) baseline(host string, now time.Time) bool {
	for i := len(b.history) - 1; i >= 0; i-- {
		e := b.history[i]
		if e.Kind == "observed" && e.Side == host {
			age := now.Sub(time.Unix(0, e.Number))
			return age >= 0 && age < time.Minute
		}
	}
	return false
}
func (r rateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	if u.Scheme != "https" || u.Host != r.host || req.Host != r.host || u.User != nil || u.RawPath != "" || u.Fragment != "" || req.Context().Err() != nil {
		return nil, errTrial
	}
	raw := u.RawQuery
	if req.Body != nil {
		if req.Method == "GET" || raw != "" || req.GetBody == nil {
			return nil, errTrial
		}
		body, err := req.GetBody()
		if err != nil {
			return nil, errTrial
		}
		data, err := io.ReadAll(io.LimitReader(body, 65537))
		ce := body.Close()
		if err != nil || ce != nil || len(data) > 65536 {
			return nil, errTrial
		}
		raw = string(data)
	}
	q, err := url.ParseQuery(raw)
	if err != nil || q.Encode() != raw || r.book.charge(r.host, req.Method, u.Path, q, true) != nil {
		return nil, errTrial
	}
	// Only this reservation owns the next observation. A crash leaves it pending.
	if req.Context().Err() != nil || !r.book.guard.window(r.book.now()) {
		r.book.observeRate(r.host, nil)
		return nil, errTrial
	}
	resp, err := r.base.RoundTrip(req)
	if err != nil && resp != nil && resp.Body != nil {
		resp.Body.Close()
		resp = nil
	}
	if !r.book.observeRate(r.host, resp) && req.Method == "GET" && resp != nil && resp.StatusCode < 400 {
		if resp.Body != nil {
			resp.Body.Close()
		}
		return nil, errTrial
	}
	return resp, err
}

// Typed outcome of reading the rate telemetry of ONE response. The status is
// the only thing a caller may branch on; the reason is safe metadata for the
// ledger and carries no header value, no key and no body.
//
// RH01: the previous reader returned a bare (usage, text, ok) triple in which
// an ABSENT x-mbx-used-weight-1m header was indistinguishable from a reported
// zero: both rendered " usage=0 orders=0/0" and only the boolean separated
// them, so the durable event could not state why the read was refused. The
// classification below separates the three cases WITHOUT changing which
// responses are acceptable: ok is computed exactly as before.
const (
	ratePresentValid = "PRESENT_VALID" // the required 1m key is present and every consistency gate passed
	rateMissing      = "MISSING"       // no used-weight key of any accepted name was served
	rateInvalid      = "INVALID"       // a key was served that cannot be trusted, or the status forbids use
)

type rateRead struct {
	usage  int64  // meaningful only when status is PRESENT_VALID
	id     string // the durable ledger text; never a header value
	status string // one of the three constants above
	reason string // safe reason class, empty for PRESENT_VALID
	orders bool   // at least one accepted order-count key was served
	ok     bool   // the unchanged admissibility of this response as an observation
}

// classifyUsage reads only the four accepted rate keys. Any other
// x-mbx-used-weight*/x-mbx-order-count* name, a repeated key, a non-numeric,
// negative or oversized value, an alias that disagrees with the required key,
// an alias served INSTEAD of the required key, a Retry-After, a 418, a 429 or a
// 5xx all yield INVALID with a reason and never a usage number.
func classifyUsage(resp *http.Response, post bool) rateRead {
	if resp == nil {
		return rateRead{id: "transport-unknown", status: rateInvalid, reason: "transport"}
	}
	info := strconv.Itoa(resp.StatusCode)
	retry := resp.Header.Values("Retry-After")
	if len(retry) > 0 {
		v := retry[0]
		if _, err := strconv.ParseUint(v, 10, 32); err != nil {
			if d, e := http.ParseTime(v); e == nil {
				v = d.UTC().Format(time.RFC3339)
			} else {
				v = "invalid"
			}
		}
		info += " retry-after=" + v
	}
	bad := func(reason string) rateRead {
		return rateRead{id: info + " telemetry=" + rateInvalid + " reason=" + reason, status: rateInvalid, reason: reason}
	}
	seen := map[string]int64{}
	for k, v := range resp.Header {
		k = strings.ToLower(k)
		if !strings.HasPrefix(k, "x-mbx-used-weight") && !strings.HasPrefix(k, "x-mbx-order-count") {
			continue
		}
		switch k {
		case "x-mbx-used-weight", "x-mbx-used-weight-1m", "x-mbx-order-count-10s", "x-mbx-order-count-1m":
		default:
			return bad("variant")
		}
		if _, ok := seen[k]; ok || len(v) != 1 {
			return bad("duplicate")
		}
		n, e := strconv.ParseUint(v[0], 10, 31)
		if e != nil {
			return bad("value")
		}
		seen[k] = int64(n)
	}
	n, has := seen["x-mbx-used-weight-1m"]
	a, ten := seen["x-mbx-order-count-10s"]
	c, min := seen["x-mbx-order-count-1m"]
	orders := ten || min
	alias, hasAlias := seen["x-mbx-used-weight"]
	switch {
	case has && hasAlias && alias != n:
		return bad("conflict")
	case !has && hasAlias:
		// An alias on its own is NEVER accepted in place of the required key.
		return bad("alias-only")
	case len(retry) > 0:
		return bad("status")
	case resp.StatusCode == 418 || resp.StatusCode == 429 || resp.StatusCode >= 500:
		return bad("status")
	case a > 20 || c > 60:
		return bad("order-count")
	case !has:
		// No used-weight key of any accepted name: the venue told us nothing
		// about its counter. No number is invented and no usage text is
		// rendered, so the durable record cannot be mistaken for a zero read.
		id := info + " telemetry=" + rateMissing
		if orders {
			id += fmt.Sprintf(" orders=%d/%d", a, c)
		}
		return rateRead{id: id, status: rateMissing, reason: "absent", orders: orders}
	case post && !(ten && min):
		return bad("post-orders")
	}
	return rateRead{usage: n, id: info + fmt.Sprintf(" usage=%d orders=%d/%d", n, a, c), status: ratePresentValid, orders: orders, ok: true}
}

// readUsage keeps the original three-value contract for every caller and test
// that already depends on it: an unreadable or absent header is still not an
// observation. Only the durable TEXT of a refused read became typed.
func readUsage(resp *http.Response, post bool) (int64, string, bool) {
	r := classifyUsage(resp, post)
	return r.usage, r.id, r.ok
}

// fundingInfoKey is the ONE charge key the narrow telemetry exception covers:
// the Demo host, GET, the fundingInfo path and an empty query, whose scope is
// recorded as "all" and whose limit is empty.
func fundingInfoKey() string {
	return demo.DemoHost + " GET " + demo.PathFundingInfo + " all"
}

// missingTelemetryLocked decides whether ONE response that served no used-weight
// key at all may complete its reservation as UNKNOWN telemetry instead of
// latching the book. The caller holds mu and is inside the ledger proposal, so
// the returned event is appended under the same locked replay as every other
// record: a crash before that append leaves the reservation PENDING, and a
// second handle replays the completion instead of repeating it.
//
// The request weight stays KNOWN throughout: fundingInfo keeps its pinned
// Upper and was precharged before the request left. UNKNOWN here denotes the
// response telemetry only; it is NOT the keyless fundingRate mechanism, which
// is untouched, and it never becomes a baseline, a usage number or a refund.
func (b *trialBook) missingTelemetryLocked(host string, r rateRead, resp *http.Response, last trialEvent, now time.Time, windowAt int, window int64) (trialEvent, bool) {
	no := trialEvent{}
	// Exactly one shape of response qualifies: 200, no used-weight key of any
	// accepted name, nothing else anomalous.
	if r.status != rateMissing || resp == nil || resp.StatusCode != 200 {
		return no, false
	}
	// Only a book under the accepted funding control, inside its own approved
	// window. The receipt binding of that control (its evidence files and the
	// absence of any fundingRate weight key) is verified once by BindRun through
	// validFundingAcceptance; the runtime gate here is the same digest every
	// other funding decision in this package uses.
	if b.guard == nil || b.guard.FundingAcceptance != fundingAcceptance || !b.guard.window(now) {
		return no, false
	}
	// Only the exact host+GET+path+empty-query reservation, never a mutation,
	// never a funding-unknown reservation, never another route or host.
	// (a dispatch ID keeps the charge key's empty trailing limit field, so the
	// comparison trims surrounding space only; a non-empty limit still differs)
	if host != demo.DemoHost || last.Kind != "dispatch" || strings.TrimSpace(last.ID) != fundingInfoKey() || last.Algo {
		return no, false
	}
	proof, pinned := b.guard.Weights[fundingInfoKey()]
	w, err := strconv.ParseInt(last.Qty, 10, 64)
	if !pinned || err != nil || w < 1 || w != proof.Upper || !proof.fresh(now) {
		return no, false
	}
	// A gap may only stand on a FRESH VALID observation of this same host in
	// this same UTC minute. A gap never becomes a baseline, never refreshes
	// one, and a rolled-over minute or an expired baseline means halt.
	if windowAt < 0 || window < 0 || !b.baseline(host, now) {
		return no, false
	}
	// The funding slots of the accepted 10-per-5-minutes budget are consumed by
	// this completion exactly as a valid read would consume one.
	if b.slots(now) >= 10 {
		return no, false
	}
	// Conservative gap accounting. Every unit reserved on this host since that
	// valid observation, THIS request included, is assumed to have been spent
	// at the venue, and nothing is credited back.
	gap := int64(0)
	for _, e := range b.history[windowAt+1:] {
		if e.Kind != "dispatch" || e.Side != host {
			continue
		}
		v, err := strconv.ParseInt(e.Qty, 10, 64)
		if err != nil || v < 1 {
			return no, false
		}
		gap += v
	}
	if gap < w {
		return no, false
	}
	// The same ceilings a valid observation would face, at their TIGHTEST: the
	// raised safety ceilings are never borrowed to admit an unknown reading.
	var total, minute, combined, burst, orders int64
	for _, e := range b.history {
		if e.Kind != "observed" && e.Kind != "dispatch" {
			continue
		}
		v, err := strconv.ParseInt(e.Qty, 10, 64)
		if err != nil || v < 0 {
			return no, false
		}
		if e.Side == host {
			total += v
		}
		if now.Sub(time.Unix(0, e.Number)) <= time.Minute {
			if e.Kind == "dispatch" && e.Algo {
				orders++
				if now.Sub(time.Unix(0, e.Number)) <= 10*time.Second {
					burst++
				}
			}
			combined += v
			if e.Side == host {
				minute += v
			}
		}
	}
	// Order counters, when the venue served them, must still agree with what
	// this book itself dispatched.
	for k, vs := range resp.Header {
		if strings.EqualFold(k, "X-MBX-ORDER-COUNT-10S") || strings.EqualFold(k, "X-MBX-ORDER-COUNT-1M") {
			limit := orders
			if strings.EqualFold(k, "X-MBX-ORDER-COUNT-10S") {
				limit = burst
			}
			if len(vs) != 1 {
				return no, false
			}
			if n, err := strconv.ParseInt(vs[0], 10, 64); err != nil || n > limit {
				return no, false
			}
		}
	}
	tm, mm, cm := int64(160000), int64(900), int64(1200)
	if total+gap > tm || minute+gap > mm || combined+gap > cm || window+gap > mm {
		return no, false
	}
	// Durable, pairable completion. Qty is the word UNKNOWN, never a number, so
	// no accounting loop can read it as consumption, as a refund or as a zero
	// observation, and no later read can mistake it for a baseline.
	return trialEvent{
		Kind:   "telemetry-missing",
		Side:   host,
		ID:     r.id + fmt.Sprintf(" route=fundingInfo reserved=%d gap=%d baseline=%d", w, gap, window),
		Number: now.UnixNano(),
		Qty:    "UNKNOWN",
	}, true
}

func (b *trialBook) observeRate(host string, resp *http.Response) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.addCheck(func() (trialEvent, bool) {
		now := b.now()
		var last trialEvent
		var total, minute, combined, window int64
		// windowAt is the ledger index of the VALID observation this minute's
		// comparison stands on, or -1 when this minute has none.
		windowAt := -1
		for i, e := range b.history {
			switch e.Kind {
			case "dispatch", "funding-unknown":
				last = e
			case "observed":
			default:
				continue
			}
			if e.Side == host && e.Kind == "observed" && time.Unix(0, e.Number).UTC().Truncate(time.Minute) == now.UTC().Truncate(time.Minute) {
				var n int64
				if _, err := fmt.Sscanf(e.ID, "%d usage=%d", new(int), &n); err != nil {
					return trialEvent{Kind: "rate-halt", Side: host}, true
				}
				window, windowAt = n, i
			}
		}
		r := classifyUsage(resp, strings.Contains(last.ID, " POST "))
		usage, id, ok := r.usage, r.id, r.ok
		halt := trialEvent{Kind: "rate-halt", ID: id, Number: now.UnixNano(), Side: host}
		if b.guard == nil && ok && usage == 0 && !b.inFlight() {
			return trialEvent{Kind: "baseline", Side: host}, true
		}
		if b.counts["rate-halt"] > 0 || !b.inFlight() || last.Side != host || !b.clockOK(now) || now.UnixNano() < last.Number {
			return halt, true
		}
		if !ok {
			// RH01 narrow exception: ONE route may complete its reservation with
			// telemetry recorded as UNKNOWN instead of latching the book, and
			// only when every conservative condition below holds. Everything
			// else - malformed, duplicate, alias-only, conflicting, a genuine
			// decrease, a bad status, a stale or absent baseline - still halts.
			if e, pass := b.missingTelemetryLocked(host, r, resp, last, now, windowAt, window); pass {
				return e, true
			}
			return halt, true
		}
		if usage < window {
			return halt, true
		}
		// Charge unexplained observed increases on top of known reservations.
		// This is a local upper guard, never attribution to an individual route.
		extra := usage - window
		if last.Kind == "dispatch" {
			w, err := strconv.ParseInt(last.Qty, 10, 64)
			if err != nil || w < 1 {
				return halt, true
			}
			extra = max(int64(0), extra-w)
		}
		var burst, orders int64
		for _, e := range b.history {
			if e.Kind != "observed" && e.Kind != "dispatch" {
				continue
			}
			v, err := strconv.ParseInt(e.Qty, 10, 64)
			if err != nil || v < 0 {
				return halt, true
			}
			if e.Side == host {
				total += v
			}
			if now.Sub(time.Unix(0, e.Number)) <= time.Minute {
				if e.Kind == "dispatch" && e.Algo {
					orders++
					if now.Sub(time.Unix(0, e.Number)) <= 10*time.Second {
						burst++
					}
				}
				combined += v
				if e.Side == host {
					minute += v
				}
			}
		}
		// Unexplained order consumption makes the safety reserve uncertain.
		for k, vs := range resp.Header {
			if strings.EqualFold(k, "X-MBX-ORDER-COUNT-10S") || strings.EqualFold(k, "X-MBX-ORDER-COUNT-1M") {
				limit := orders
				if strings.EqualFold(k, "X-MBX-ORDER-COUNT-10S") {
					limit = burst
				}
				if n, err := strconv.ParseInt(vs[0], 10, 64); err != nil || n > limit {
					return halt, true
				}
			}
		}
		tm, mm, cm := int64(160000), int64(900), int64(1200)
		if host == market.PublicHost {
			tm, mm = 27000, 540
		} else if last.Algo && strings.Contains(last.ID, " DELETE ") || b.active || b.phase == "recovery" {
			tm, mm, cm = 180000, 1200, 1500
		}
		if total+extra > tm || minute+extra > mm || combined+extra > cm || usage > mm {
			return halt, true
		}
		// Retire only a prefix witnessed for the entire interval by this handle.
		// Later handles replay the witness, but cannot age out unwitnessed slots.
		retired := 0
		for i, t := range b.seenFunding {
			if now.Sub(time.Unix(0, b.history[i].Number)) > 300*time.Second && b.steady().Sub(t) > 300*time.Second && i > retired {
				retired = i
			}
		}
		return trialEvent{Kind: "observed", RetireThrough: retired, Side: host, ID: id, Number: now.UnixNano(), Qty: strconv.FormatInt(extra, 10), Algo: last.Kind == "funding-unknown" || strings.Contains(last.ID, " "+demo.PathFundingInfo+" ")}, true
	}) != nil {
		b.broken = true
	}
	return !b.broken && b.counts["rate-halt"] == 0
}
func (b *trialBook) handover() string {
	var ids []string
	for id := range b.submitted {
		e := b.submitted[id]
		ids = append(ids, fmt.Sprintf("%s:venue=%d conditional=%t qty=%s submitted_type=%s trigger=%s submitted_ns=%d", id, b.owned[id].Number, e.Algo, e.Qty, e.OrderType, e.Trigger, e.SubmittedAt))
	}
	reason := "pending or unreadable ledger"
	for i := len(b.history) - 1; i >= 0; i-- {
		if b.history[i].Kind == "rate-halt" {
			reason = b.history[i].ID
			break
		}
	}
	return fmt.Sprintf("HANDOVER reason=%s Binance HTTP held UTC=%s last entry=%s %g IDs=%v protection and remaining quantity UNKNOWN verify last native stop and fills, do not resend; counters=%v", reason, b.now().UTC().Format(time.RFC3339), b.side, b.qty, ids, b.counts)
}
