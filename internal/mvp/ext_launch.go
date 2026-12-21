package mvp

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

const parentPin = "7403aab7f6b9444a8a8e4178c43020f3da0b0824fff2884da61237b299a2333d"

// TunnelBinding contains no credentials. The attended parent owns the actual
// process, signal, wait, identity checks and monitoring of the billed edge.
type TunnelBinding struct {
	Helper, Version, Binary, ConfigDigest, Origin, Upstream, Path, QuotaProof, StopSignal string
	Argv                                                                                  []string
	Destinations                                                                          []struct {
		Host, Protocol, SNI                 string
		Port, Connections, KeepaliveSeconds int
	}
	WaitSeconds, Launches                           int
	NoInspection, NoUpdates, NoReconnect, NoOverage bool
}

func evidenceFile(h string) bool { return pin(h) && verifyFile(filepath.Join("run/proofs", h), h) }
func (g *RunGuard) launchProof() bool {
	// The COMMON proof loop runs in every scope: review, account, FX and every
	// single weight digest must be present as its own evidence file.
	if !evidenceFile(g.Review) || !evidenceFile(g.AccountRef) || !evidenceFile(g.FXProof) || len(g.Weights) == 0 {
		return false
	}
	for _, w := range g.Weights {
		if !evidenceFile(w.Digest) {
			return false
		}
	}
	// A restricted book launches no tunnel, so there is no tunnel binding to
	// verify. The attended parent helper is still pinned — scopeBound verifies
	// it directly by absolute path against the same parentPin — and no field of
	// a tunnel binding may be substituted for it.
	if g.restricted() {
		return true
	}
	if !evidenceFile(g.TunnelProof) {
		return false
	}
	raw, e := os.ReadFile(filepath.Join("run/proofs", g.TunnelProof))
	var t TunnelBinding
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if e != nil || len(raw) > 65536 || digest(raw) != g.TunnelProof || !json.Valid(raw) || d.Decode(&t) != nil || !verifyFile(t.Helper, parentPin) || len(t.Argv) < 2 || !filepath.IsAbs(t.Argv[0]) || !verifyFile(t.Argv[0], t.Binary) || t.Version == "" || !evidenceFile(t.ConfigDigest) || !evidenceFile(t.QuotaProof) || t.Origin != g.Origin || t.Upstream != "127.0.0.1:8787" || t.Path != "/interactions" || t.Launches != 1 || !t.NoInspection || !t.NoUpdates || !t.NoReconnect || !t.NoOverage || t.StopSignal != "TERM" || t.WaitSeconds <= 0 || len(t.Destinations) == 0 {
		return false
	}
	for _, v := range t.Destinations {
		if v.Host == "" || v.SNI == "" || v.Protocol == "" || v.Port < 1 || v.Port > 65535 || v.Connections <= 0 || v.KeepaliveSeconds <= 0 {
			return false
		}
	}
	return true
}
func (b *trialBook) late() bool {
	end := map[string]int{"long": 80, "short": 110, "preflight": 155}[b.phase]
	// The restricted scope ends at the N3 bound instead of continuing into the
	// deferred stages, so the same boundary that refuses a late launch also
	// makes the stage terminal and runs the owned close-out.
	//
	// Under the Owner-authorized TWO-HOUR session these deadlines are MAXIMA,
	// not dwell times: no stage has to use its whole slice, and none may run
	// past it. SHORT ends at +95m so the short→recovery handoff and the single
	// N3 launch still fit before the open authority closes, and the recovery
	// stage ends exactly AT that authority (+105m), which is where the owned
	// close-out begins and runs inside the declared 15-minute grace. The
	// deferred full-scope deadlines are untouched.
	if b.guard.restricted() {
		switch b.phase {
		case "short":
			end = 95
		case "recovery":
			end = int(extS04Approved / time.Minute)
		}
	}
	return end != 0 && !b.now().Before(b.guard.Start.Add(time.Duration(end)*time.Minute))
}
func (b *trialBook) bindBook(step string) bool {
	if b.tag("bound-run") != b.id && (b.phase != "setup" || step == "advance" || b.mark("bound-run", b.id) != nil) {
		return false
	}
	if b.phase == "setup" {
		m := 55
		if step == "inventory" || step == "diagnose" || step == "books" {
			m = 30
		}
		if !b.now().Before(b.guard.Start.Add(time.Duration(m) * time.Minute)) {
			return false
		}
	}
	return true
}
