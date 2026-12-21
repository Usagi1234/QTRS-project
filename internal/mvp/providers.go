package mvp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// REAL PROVIDER CLIENTS (DMVP-01).
//
// r1's ProviderAdapter refused in both directions, so the request shape, the
// response parsing, the usage accounting and the schema enforcement had never
// been written. Those are exactly the parts that decide whether a model's
// answer can be trusted, and they are written here.
//
// Nothing in this file makes a billable call by default:
//
//   - ai.providers_enabled must be true in the runtime policy, AND
//   - the adapter's API key must be present in the named environment variable.
//
// With either missing, ProposeEntry and ReviewPosition refuse before building a
// request. The tests drive these clients against a LOOPBACK stub with a fake
// key, so the real paths are exercised without a billable call and without a
// real credential.
//
// Three rules are structural:
//
//  1. The key is read from the environment by NAME, is never logged, never
//     appears in an error and is never written to a report.
//  2. The model gets the Brief's JSON and nothing else. The Brief's internal
//     request identity is excluded from that JSON by its struct tag.
//  3. The answer is parsed STRICTLY. Unknown fields are refused, the action
//     must be one of the closed set, and prose that merely contains a keyword
//     is refused — because the one thing a model is good at is producing
//     plausible text that is not what was asked for.

// Pinned provider endpoints. They are constants: a configurable model endpoint
// is a way to send a brief to an unaudited destination.
const (
	openAIChatEndpoint    = "https://api.openai.com/v1/chat/completions"
	anthropicMsgsEndpoint = "https://api.anthropic.com/v1/messages"
	anthropicAPIVersion   = "2023-06-01"
)

// Provider errors.
var (
	// ErrProviderKeyMissing means the named environment variable is empty.
	ErrProviderKeyMissing = errors.New("mvp: the provider API key environment variable is not set")
	// ErrProviderSchema means the provider's answer did not match the strict
	// response contract.
	ErrProviderSchema = errors.New("mvp: the provider answer did not match the strict response schema")
)

// maxProviderBodyBytes caps a provider response.
const maxProviderBodyBytes = 1 << 20

// systemPrompt is the instruction the model is given. It states the contract
// and nothing about the account.
const systemPrompt = "You are a trading-signal function. Read the JSON market brief and answer with ONE " +
	"JSON object and no other text: " + ResponseContract + ". Do not explain, do not add fields, do not " +
	"wrap the JSON in markdown. If the brief is insufficient, answer NO_TRADE with low confidence."

// systemPromptManage is the management counterpart.
const systemPromptManage = "You are a position-review function. Read the JSON brief, which includes the " +
	"open position, and answer with ONE JSON object and no other text: " + ResponseContractManage +
	". Do not explain, do not add fields, do not wrap the JSON in markdown."

// HTTPProvider is a real HTTP model provider.
type HTTPProvider struct {
	trial       *trialBook
	AdapterName string
	// Kind selects the wire format: ProviderOpenAI or ProviderAnthropic.
	Kind string
	// Model is the model identifier sent to the provider.
	Model string
	// Enabled mirrors ai.providers_enabled.
	Enabled bool
	// KeyEnvVar is the NAME of the environment variable holding the key.
	KeyEnvVar string
	// MaxOutputTokens bounds the answer, which bounds the bill.
	MaxOutputTokens int
	MaxUSDPerToken  float64
	maxTotal        int
	// Timeout bounds one call.
	Timeout time.Duration

	hc *http.Client
	// testBase, when set, replaces scheme+host for a LOOPBACK stub only.
	testBase *url.URL
}

// Provider wire formats.
const (
	ProviderOpenAI    = "openai-compatible"
	ProviderAnthropic = "anthropic"
)

// NewHTTPProvider builds a provider client. It performs no I/O.
func NewHTTPProvider(name, kind, model, keyEnvVar string, enabled bool, timeout time.Duration) (
	*HTTPProvider, error) {
	switch kind {
	case ProviderOpenAI, ProviderAnthropic:
	default:
		return nil, fmt.Errorf("%w: provider kind %q is not supported", ErrConfigInvalid, kind)
	}
	if strings.TrimSpace(name) == "" || strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("%w: a provider needs an adapter name and a model", ErrConfigInvalid)
	}
	if strings.Contains(keyEnvVar, "-") && len(keyEnvVar) > 40 {
		// A long value with key-ish punctuation is far more likely to be a
		// pasted credential than a variable name.
		return nil, fmt.Errorf("%w: api_key_env must be the NAME of an environment variable, not a key",
			ErrConfigInvalid)
	}
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	return &HTTPProvider{
		AdapterName: name, Kind: kind, Model: model, Enabled: enabled, KeyEnvVar: keyEnvVar,
		MaxOutputTokens: 400, Timeout: timeout,
		hc: &http.Client{Timeout: timeout, Transport: tr, CheckRedirect: func(*http.Request,
			[]*http.Request) error {
			return errors.New("mvp: provider redirects are refused")
		}},
	}, nil
}

// newHTTPProviderForTestBase aims a provider client at a LOOPBACK stub.
//
// It is unexported, and it refuses a non-loopback base, so no production path
// can redirect a brief away from the pinned endpoint.
func newHTTPProviderForTestBase(base, name, kind, model, keyEnvVar string) (*HTTPProvider, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	switch u.Hostname() {
	case "127.0.0.1", "localhost", "::1":
	default:
		return nil, fmt.Errorf("%w: a provider test base must be loopback", ErrConfigInvalid)
	}
	p, err := NewHTTPProvider(name, kind, model, keyEnvVar, true, 5*time.Second)
	if err != nil {
		return nil, err
	}
	p.testBase = u
	return p, nil
}

// Name is the adapter name used in the entry policy.
func (p *HTTPProvider) Name() string { return p.AdapterName }

// key reads the credential. The VALUE is returned to the caller for one
// request and never stored, logged or wrapped into an error.
func (p *HTTPProvider) key() (string, error) {
	if strings.TrimSpace(p.KeyEnvVar) == "" {
		return "", fmt.Errorf("%w: no environment variable is configured for %s", ErrProviderKeyMissing,
			p.AdapterName)
	}
	v := strings.TrimSpace(os.Getenv(p.KeyEnvVar))
	if v == "" {
		return "", fmt.Errorf("%w: %s is empty", ErrProviderKeyMissing, p.KeyEnvVar)
	}
	return v, nil
}

// providerBytesPerToken is the DELIBERATELY LOW bytes-per-token ratio used to
// estimate a prompt before it is sent. Real tokenizers average about four
// bytes per token for this kind of JSON, so three over-estimates the prompt and
// the resulting bound is conservative.
//
// providerFramingTokens covers the role framing and the response-format
// envelope the provider adds around the payload.
const (
	providerBytesPerToken = 3
	providerFramingTokens = 64
)

// ProposeEntry asks for an entry decision.
func (p *HTTPProvider) ProposeEntry(ctx context.Context, b Brief) (RawResponse, error) {
	return p.ask(ctx, systemPrompt, b)
}

// ReviewPosition asks for a management decision.
func (p *HTTPProvider) ReviewPosition(ctx context.Context, b Brief) (RawResponse, error) {
	if b.OpenPosition == nil {
		return RawResponse{}, fmt.Errorf("%w: a management call must describe the open position",
			ErrProposalInvalid)
	}
	return p.ask(ctx, systemPromptManage, b)
}

func (p *HTTPProvider) ask(ctx context.Context, system string, b Brief) (RawResponse, error) {
	if !p.Enabled {
		return RawResponse{}, fmt.Errorf("%w: %s", ErrProvidersDisabled, p.AdapterName)
	}
	apiKey, err := p.key()
	if err != nil {
		return RawResponse{}, fmt.Errorf("%w: %v", ErrProviderUnavailable, err)
	}
	// The brief is serialized ONCE and that exact payload is what is sent. The
	// internal request identity is excluded by its struct tag, so no identifier
	// of ours crosses the boundary.
	briefJSON, err := json.Marshal(b)
	if err != nil {
		return RawResponse{}, fmt.Errorf("%w: the brief could not be serialized", ErrProposalInvalid)
	}
	if bytes.Contains(bytes.ToLower(briefJSON), []byte("api_key")) {
		return RawResponse{}, errors.New("mvp: refusing to send a brief that mentions a credential")
	}

	var body []byte
	endpoint := openAIChatEndpoint
	switch p.Kind {
	case ProviderOpenAI:
		body, err = json.Marshal(map[string]any{
			"model": p.Model,
			"messages": []map[string]string{
				{"role": "system", "content": system},
				{"role": "user", "content": string(briefJSON)},
			},
			"max_completion_tokens": p.MaxOutputTokens,
			"temperature":           0,
			"response_format":       map[string]string{"type": "json_object"},
		})
	case ProviderAnthropic:
		endpoint = anthropicMsgsEndpoint
		body, err = json.Marshal(map[string]any{
			"model":       p.Model,
			"system":      system,
			"max_tokens":  p.MaxOutputTokens,
			"temperature": 0,
			"messages": []map[string]string{
				{"role": "user", "content": string(briefJSON)},
			},
		})
	}
	if err != nil {
		return RawResponse{}, fmt.Errorf("mvp: the %s request could not be built", p.AdapterName)
	}
	// The per-call ceiling is a TOKEN ceiling, so the bound is computed in
	// tokens: a conservative estimate of the prompt plus a fixed framing
	// allowance plus the whole output the request may consume.
	//
	// EXT-R3-04: this compared request BYTES with a token cap, so a 1165-byte
	// brief plus 1200 output tokens "exceeded" 2000 tokens and every accounted
	// paid call was refused before transport. A bound in the wrong unit is not
	// a tighter bound, it is a different bound: it refused what the budget
	// allowed, and nothing noticed because the preflight bypassed this path.
	if est := len(body)/providerBytesPerToken + providerFramingTokens + p.MaxOutputTokens; p.maxTotal > 0 &&
		est > p.maxTotal {
		return RawResponse{}, fmt.Errorf("%w: the %s request would need about %d tokens, above the "+
			"per-call ceiling %d", ErrProviderUnavailable, p.AdapterName, est, p.maxTotal)
	}
	if p.trial != nil {
		var fields map[string]any
		if err = json.Unmarshal(body, &fields); err != nil {
			return RawResponse{}, errTrial
		}
		delete(fields, "temperature")
		if p.Kind == ProviderOpenAI {
			fields["service_tier"] = "default"
			fields["reasoning_effort"] = "low"
			// Explicit mode with no breakpoints disables implicit prompt caching.
			fields["prompt_cache_options"] = map[string]string{"mode": "explicit"}
			delete(fields, "response_format")
		} else {
			fields["service_tier"] = "standard_only"
			fields["speed"] = "standard"
			fields["output_config"] = map[string]string{"effort": "low"}
		}
		body, err = json.Marshal(fields)
		if err != nil || len(body) > 4200 || p.MaxOutputTokens != 1200 || p.MaxUSDPerToken != 0.00001 ||
			!(p.Kind == ProviderOpenAI && p.Model == "gpt-6.2-sol" && p.Name() == "gpt" || p.Kind == ProviderAnthropic && p.Model == "claude-sonnet-5-5" && p.Name() == "claude") {
			return RawResponse{}, errTrial
		}
	}
	if p.testBase != nil {
		u, perr := url.Parse(endpoint)
		if perr != nil {
			return RawResponse{}, perr
		}
		u.Scheme, u.Host = p.testBase.Scheme, p.testBase.Host
		endpoint = u.String()
	}

	cctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return RawResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	switch p.Kind {
	case ProviderOpenAI:
		req.Header.Set("Authorization", "Bearer "+apiKey)
	case ProviderAnthropic:
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", anthropicAPIVersion)
	}

	inputLimit := 4800
	if p.trial != nil {
		if p.Kind == ProviderAnthropic {
			req.Header.Set("anthropic-version", "2026-10-21")
		}
		if g := p.trial.guard; g != nil {
			inputLimit = g.liveBound(p.trial.now(), p.Name(), p.Model, body)
			if inputLimit == 0 {
				return RawResponse{}, errTrial
			}
		}
		if err = p.trial.paid(p.Name()); err != nil {
			return RawResponse{}, err
		}
	}
	resp, derr := p.hc.Do(req)
	if derr != nil {
		// The URL and headers can carry the credential, so the transport error
		// is reduced to a class.
		return RawResponse{}, fmt.Errorf("%w: the %s call failed in transport", ErrProviderUnavailable,
			p.AdapterName)
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxProviderBodyBytes+1))
	_ = resp.Body.Close()
	if rerr != nil {
		return RawResponse{}, fmt.Errorf("%w: the %s answer could not be read", ErrProviderUnavailable,
			p.AdapterName)
	}
	if len(raw) > maxProviderBodyBytes {
		return RawResponse{}, fmt.Errorf("%w: the %s answer exceeded the size cap", ErrProviderUnavailable,
			p.AdapterName)
	}
	if resp.StatusCode != http.StatusOK {
		// A provider HTTP failure may still have been billed, which is why the
		// caller charges the attempt regardless of this error.
		return RawResponse{}, fmt.Errorf("%w: %s answered HTTP %d", ErrProviderUnavailable, p.AdapterName,
			resp.StatusCode)
	}
	parse := parseOpenAI
	if p.Kind == ProviderAnthropic {
		parse = parseAnthropic
	}
	answer, err := parse(raw)
	if p.trial != nil && (err != nil || !p.trialUsage(raw, answer, inputLimit) || p.trial.usage(p.Name(), answer.TokensUsed) != nil) {
		return RawResponse{}, errTrial
	}
	return answer, err
}

// parseOpenAI reads an OpenAI-compatible answer and its ACTUAL usage.
func parseOpenAI(raw []byte) (RawResponse, error) {
	var env struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return RawResponse{}, fmt.Errorf("%w: the envelope is not JSON", ErrProviderSchema)
	}
	if len(env.Choices) == 0 {
		return RawResponse{}, fmt.Errorf("%w: the answer carries no choice", ErrProviderSchema)
	}
	out, err := parseStrictDecision(env.Choices[0].Message.Content)
	if err != nil {
		return RawResponse{}, err
	}
	// Usage is taken EXACTLY as reported. A missing usage block is UNKNOWN, not
	// zero: r1 would have booked it as free.
	if env.Usage != nil {
		out.UsageReported = true
		out.TokensUsed = env.Usage.TotalTokens
		if out.TokensUsed == 0 {
			out.TokensUsed = env.Usage.PromptTokens + env.Usage.CompletionTokens
		}
	}
	if env.Choices[0].FinishReason == "length" {
		return out, fmt.Errorf("%w: the answer was truncated by the output limit, so it is incomplete",
			ErrProviderSchema)
	}
	return out, nil
}

// parseAnthropic reads an Anthropic answer and its ACTUAL usage.
func parseAnthropic(raw []byte) (RawResponse, error) {
	var env struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return RawResponse{}, fmt.Errorf("%w: the envelope is not JSON", ErrProviderSchema)
	}
	text := ""
	for _, c := range env.Content {
		if c.Type == "text" {
			text += c.Text
		}
	}
	out, err := parseStrictDecision(text)
	if err != nil {
		return RawResponse{}, err
	}
	if env.Usage != nil {
		out.UsageReported = true
		out.TokensUsed = env.Usage.InputTokens + env.Usage.OutputTokens
	}
	if env.StopReason == "max_tokens" {
		return out, fmt.Errorf("%w: the answer hit the output limit, so it is incomplete", ErrProviderSchema)
	}
	return out, nil
}

// parseStrictDecision enforces the response contract on the model's text.
//
// STRICT means strict: exactly one JSON object, no unknown fields, no markdown
// fence, no prose before or after. Anything else is refused rather than
// salvaged — a model that did not answer the question must not have its text
// mined for something that looks like an answer.
func parseStrictDecision(text string) (RawResponse, error) {
	s := strings.TrimSpace(text)
	if s == "" {
		return RawResponse{}, fmt.Errorf("%w: the answer is empty", ErrProviderSchema)
	}
	if len(s) > 8192 {
		return RawResponse{}, fmt.Errorf("%w: the answer is far longer than the contract allows",
			ErrProviderSchema)
	}
	if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") {
		return RawResponse{}, fmt.Errorf("%w: the answer is not a single bare JSON object", ErrProviderSchema)
	}
	keys := json.NewDecoder(strings.NewReader(s))
	if _, err := keys.Token(); err != nil {
		return RawResponse{}, ErrProviderSchema
	}
	seen := map[string]bool{}
	for keys.More() {
		k, err := keys.Token()
		name, ok := k.(string)
		if err != nil || !ok || seen[name] || (name != "action" && name != "confidence" && name != "rationale") {
			return RawResponse{}, ErrProviderSchema
		}
		seen[name] = true
		var val json.RawMessage
		if keys.Decode(&val) != nil || string(val) == "null" {
			return RawResponse{}, ErrProviderSchema
		}
	}
	dec := json.NewDecoder(strings.NewReader(s))
	// An unknown field means the answer is not the contract. It is refused
	// rather than ignored: a field this code does not understand may be the one
	// carrying the model's actual intent.
	dec.DisallowUnknownFields()
	var body struct {
		Action     string   `json:"action"`
		Confidence *float64 `json:"confidence"`
		Rationale  string   `json:"rationale"`
	}
	if err := dec.Decode(&body); err != nil {
		return RawResponse{}, fmt.Errorf("%w: %v", ErrProviderSchema, err)
	}
	// Exactly one object: trailing content is refused.
	if dec.More() {
		return RawResponse{}, fmt.Errorf("%w: the answer carries more than one JSON value",
			ErrProviderSchema)
	}
	if strings.TrimSpace(body.Action) == "" {
		return RawResponse{}, fmt.Errorf("%w: the answer names no action", ErrProviderSchema)
	}
	if body.Confidence == nil {
		return RawResponse{}, fmt.Errorf("%w: the answer carries no confidence", ErrProviderSchema)
	}
	return RawResponse{
		Action: body.Action, Confidence: *body.Confidence, Rationale: body.Rationale,
	}, nil
}

var _ Adapter = (*HTTPProvider)(nil)

// A missing, contradictory or out-of-tier response leaves the paid reservation
// unresolved. A subsequent retry must never turn that into zero cost.
func (p *HTTPProvider) trialUsage(raw []byte, out RawResponse, inputLimit int) bool {
	var u struct {
		Model   string
		Tier    string `json:"service_tier"`
		Stop    string `json:"stop_reason"`
		Choices []struct {
			Finish string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			Tier    string `json:"service_tier"`
			Speed   string
			In      int `json:"input_tokens"`
			Out     int `json:"output_tokens"`
			Write   int `json:"cache_creation_input_tokens"`
			Read    int `json:"cache_read_input_tokens"`
			Details struct {
				Cached  int `json:"cached_tokens"`
				Written int `json:"cache_write_tokens"`
			} `json:"prompt_tokens_details"`
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
			Total      int `json:"total_tokens"`
		}
	}
	if json.Unmarshal(raw, &u) != nil || u.Model != p.Model || !out.UsageReported {
		return false
	}
	a := u.Usage
	if p.Kind == ProviderOpenAI {
		return a.Details.Cached == 0 && a.Details.Written == 0 && u.Tier == "default" && len(u.Choices) == 1 && u.Choices[0].Finish == "stop" && a.Prompt > 0 && a.Prompt <= inputLimit && a.Completion > 0 && a.Completion <= 1200 && a.Prompt+a.Completion == a.Total
	}
	return u.Stop == "end_turn" && a.Tier == "standard" && a.Speed == "standard" && a.Read == 0 && a.Write == 0 && a.In > 0 && a.In <= inputLimit && a.Out > 0 && a.Out <= 1200
}
