package mvp

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Supported only with independent proof of this exact segmentation, rank
// order, no normalization/special expansion and additive framing ceiling.
type tokenContract struct {
	Algorithm, Model, Binary, Vocabulary, Pricing, Entitlement, FramingSource, Split string
	AsOf, Expires                                                                    time.Time
	Framing, MaxOutput                                                               int
	NanoUSDPerToken                                                                  int64
}

const counterAlgorithm = "re2-cover-utf8-ranked-bpe-leftmost-v1/system-user-separate"

type localBPE struct {
	split    *regexp.Regexp
	ranks    map[string]int
	contract string
}

func proofBytes(h string) ([]byte, error) {
	if !pin(h) {
		return nil, errTrial
	}
	path := filepath.Join("run/proofs", h)
	fi, e := os.Lstat(path)
	if e != nil || !fi.Mode().IsRegular() || fi.Size() < 1 || fi.Size() > 16<<20 {
		return nil, errTrial
	}
	raw, e := os.ReadFile(path)
	if e != nil || digest(raw) != h {
		return nil, errTrial
	}
	return raw, nil
}

// Canonical JSON excludes duplicate keys, extra fields and trailing data.
func exactJSON(raw []byte, v any) bool {
	if json.Unmarshal(raw, v) != nil {
		return false
	}
	out, e := json.Marshal(v)
	return e == nil && bytes.Equal(raw, out)
}
func (g *RunGuard) loadCounters(now time.Time) bool {
	if len(g.Providers) != 2 {
		return false
	}
	loaded := make(map[string]ProviderProof, 2)
	for k, model := range map[string]string{"gpt": "gpt-6.2-sol", "claude": "claude-sonnet-5-5"} {
		p := g.Providers[k]
		if !p.ready(now, model) || p.Tokenizer != g.Binary || len(p.InputTokens) != 0 || !evidenceFile(p.Digest) || !evidenceFile(p.Entitlement) {
			return false
		}
		raw, e := proofBytes(p.Contract)
		var c tokenContract
		if e != nil || !exactJSON(raw, &c) || len(c.Split) > 1024 || c.Split == "" || !evidenceFile(c.FramingSource) {
			return false
		}
		expected := tokenContract{counterAlgorithm, model, g.Binary, p.Vocabulary, p.Digest, p.Entitlement, c.FramingSource, c.Split, p.AsOf, p.Expires, p.Framing, p.MaxOutput, p.NanoUSDPerToken}
		if c != expected {
			return false
		}
		re, e := regexp.Compile(c.Split)
		if e != nil || re.MatchString("") {
			return false
		}
		data, e := proofBytes(p.Vocabulary)
		var vocab [][]byte
		if e != nil || bytes.Count(data, []byte(",")) > 500000 || !exactJSON(data, &vocab) || len(vocab) <= 256 {
			return false
		}
		ranks := make(map[string]int, len(vocab))
		for i, v := range vocab {
			if len(v) == 0 || len(v) > 512 {
				return false
			}
			if _, ok := ranks[string(v)]; ok {
				return false
			}
			ranks[string(v)] = i
		}
		for i := 0; i < 256; i++ {
			if _, ok := ranks[string([]byte{byte(i)})]; !ok {
				return false
			}
		}
		p.counter = &localBPE{re, ranks, p.Contract}
		loaded[k] = p
	}
	g.Providers = loaded
	return true
}

// Every regex piece must cover its input exactly. Merge the lowest ranked
// adjacent pair first, resolving ties left to right. No byte-count fallback.
func (b *localBPE) count(s string) (int, bool) {
	pos, total := 0, 0
	for _, m := range b.split.FindAllStringIndex(s, -1) {
		if m[0] != pos || m[1] <= pos {
			return 0, false
		}
		ends := make([]int, m[1]-pos+1)
		for i := range ends {
			ends[i] = pos + i
		}
		for {
			best, at := len(b.ranks), -1
			for i := 1; i+1 < len(ends); i++ {
				if r, ok := b.ranks[s[ends[i-1]:ends[i+1]]]; ok && r < best {
					best, at = r, i
				}
			}
			if at < 0 {
				break
			}
			ends = append(ends[:at], ends[at+1:]...)
		}
		total += len(ends) - 1
		pos = m[1]
	}
	return total, pos == len(s) && total > 0
}

func (g *RunGuard) liveBound(now time.Time, k, model string, body []byte) int {
	p := g.Providers[k]
	if len(body) == 0 || len(body) > 4200 || !g.window(now) || !now.Before(g.TunnelExpiry) || !p.ready(now, model) || p.counter == nil || p.counter.contract != p.Contract {
		return 0
	}
	var wire struct {
		System   string
		Messages []struct{ Role, Content string }
	}
	if json.Unmarshal(body, &wire) != nil || len(wire.Messages) == 0 {
		return 0
	}
	user := wire.Messages[len(wire.Messages)-1].Content
	system := wire.System
	fields := map[string]any{"model": model}
	messages := []map[string]string{{"role": "user", "content": user}}
	switch k {
	case "gpt":
		system = wire.Messages[0].Content
		messages = append([]map[string]string{{"role": "system", "content": system}}, messages...)
		fields["prompt_cache_options"] = map[string]string{"mode": "explicit"}
		fields["max_completion_tokens"], fields["service_tier"], fields["reasoning_effort"] = 1200, "default", "low"
	case "claude":
		fields["system"], fields["max_tokens"], fields["service_tier"], fields["speed"] = system, 1200, "standard_only", "standard"
		fields["output_config"] = map[string]string{"effort": "low"}
	default:
		return 0
	}
	fields["messages"] = messages
	expected, e := json.Marshal(fields)
	if e != nil || !bytes.Equal(expected, body) || system != systemPrompt && system != systemPromptManage || !json.Valid([]byte(user)) {
		return 0
	}
	remaining := 4800 - p.Framing
	for _, segment := range []string{system, user} {
		n, ok := p.counter.count(segment)
		if !ok || n > remaining {
			return 0
		}
		remaining -= n
	}
	return 4800 - remaining
}
