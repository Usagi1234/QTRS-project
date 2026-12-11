package mvp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TESTS FOR THE REAL PROVIDER CLIENTS.
//
// Every call here goes to an httptest stub on the loopback interface with a
// fake key in a test-only environment variable. The request shape, the auth
// header placement, the strict schema enforcement and the usage accounting are
// all exercised on the real code paths; no billable call is made and no real
// credential exists in this process.

const testKeyEnv = "QTRS_TEST_PROVIDER_KEY"
const testKeyValue = "sk-test-not-a-real-key"

type providerStub struct {
	srv *httptest.Server
	// Last captures what the client actually sent.
	LastPath   string
	LastAuth   string
	LastXKey   string
	LastVer    string
	LastBody   map[string]any
	Calls      int
	Status     int
	Reply      string
	ReplyBytes []byte
}

func newProviderStub(t *testing.T, reply string) *providerStub {
	t.Helper()
	s := &providerStub{Status: http.StatusOK, Reply: reply}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Calls++
		s.LastPath = r.URL.Path
		s.LastAuth = r.Header.Get("Authorization")
		s.LastXKey = r.Header.Get("x-api-key")
		s.LastVer = r.Header.Get("anthropic-version")
		var body map[string]any
		dec := json.NewDecoder(r.Body)
		_ = dec.Decode(&body)
		s.LastBody = body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s.Status)
		if s.ReplyBytes != nil {
			_, _ = w.Write(s.ReplyBytes)
			return
		}
		_, _ = w.Write([]byte(s.Reply))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func openAIReply(content string, usage string) string {
	u := ""
	if usage != "" {
		u = `,"usage":` + usage
	}
	return fmt.Sprintf(`{"choices":[{"message":{"content":%s},"finish_reason":"stop"}]%s}`,
		mustJSONString(content), u)
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func testBrief(t *testing.T) Brief {
	t.Helper()
	cfg := loopbackConfig(t)
	tf, err := TimeframeDuration(cfg.Feed.Timeframe)
	if err != nil {
		t.Fatalf("timeframe: %v", err)
	}
	at := loopbackAt.Truncate(tf)
	bars := SyntheticBars(*cfg.Feed.WarmupBars+2, tf, at, 100000, 25)
	snap, err := BuildSnapshot(cfg, cfg.Account.Symbol, tf, bars, at, false, false)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	b := BriefFor(cfg, snap)
	b.Context = NewAIRequest(PurposeEntryProposal, snap, "session-1", "", at, *cfg.AI.MaxStaleness)
	return b
}

func TestAProviderRefusesBeforeSpendingAnythingWhenItIsNotEnabledOrNotKeyed(t *testing.T) {
	stub := newProviderStub(t, openAIReply(`{"action":"LONG","confidence":0.7}`, `{"total_tokens":10}`))
	b := testBrief(t)

	// Disabled: the switch is off, so no request may be built at all.
	p, err := NewHTTPProvider("gpt", ProviderOpenAI, "test-model", testKeyEnv, false, time.Second)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	t.Setenv(testKeyEnv, testKeyValue)
	if _, err := p.ProposeEntry(context.Background(), b); !errors.Is(err, ErrProvidersDisabled) {
		t.Fatalf("a disabled provider called out anyway: %v", err)
	}

	// Enabled but unkeyed.
	q, err := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "test-model", testKeyEnv)
	if err != nil {
		t.Fatalf("building the loopback provider failed: %v", err)
	}
	t.Setenv(testKeyEnv, "")
	_, err = q.ProposeEntry(context.Background(), b)
	if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("an unkeyed provider produced %v", err)
	}
	if !strings.Contains(err.Error(), testKeyEnv) {
		t.Fatalf("the error should name the missing VARIABLE: %v", err)
	}
	if stub.Calls != 0 {
		t.Fatalf("%d requests were made without a key", stub.Calls)
	}
}

func TestAProviderClientCannotBeAimedAwayFromThePinnedEndpoint(t *testing.T) {
	for _, base := range []string{"https://example.com", "http://10.0.0.5:8080", "https://api.openai.com"} {
		if _, err := newHTTPProviderForTestBase(base, "gpt", ProviderOpenAI, "m", testKeyEnv); err == nil {
			t.Fatalf("a provider was aimed at %s", base)
		}
	}
	if _, err := NewHTTPProvider("gpt", "some-other-wire-format", "m", testKeyEnv, true, 0); err == nil {
		t.Fatal("an unsupported wire format was accepted")
	}
	if _, err := NewHTTPProvider("", ProviderOpenAI, "m", testKeyEnv, true, 0); err == nil {
		t.Fatal("a provider with no adapter name was accepted")
	}
	if _, err := NewHTTPProvider("gpt", ProviderOpenAI, "", testKeyEnv, true, 0); err == nil {
		t.Fatal("a provider with no model was accepted")
	}
	// A pasted credential in place of a variable NAME is refused.
	pasted := "sk-proj-" + strings.Repeat("a1b2-", 10)
	if _, err := NewHTTPProvider("gpt", ProviderOpenAI, "m", pasted, true, 0); err == nil {
		t.Fatal("a pasted credential was accepted as an environment variable name")
	}
}

func TestTheOpenAIRequestCarriesTheKeyInTheHeaderAndTheBriefInTheBody(t *testing.T) {
	stub := newProviderStub(t, openAIReply(`{"action":"LONG","confidence":0.72,"rationale":"trend"}`,
		`{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}`))
	t.Setenv(testKeyEnv, testKeyValue)
	p, err := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "test-model", testKeyEnv)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	b := testBrief(t)

	out, err := p.ProposeEntry(context.Background(), b)
	if err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	if out.Action != "LONG" || out.Confidence != 0.72 || out.Rationale != "trend" {
		t.Fatalf("the answer was not parsed: %+v", out)
	}
	// Usage is taken EXACTLY as reported, and is marked as reported.
	if !out.UsageReported || out.TokensUsed != 150 {
		t.Fatalf("usage: reported=%t tokens=%d", out.UsageReported, out.TokensUsed)
	}
	if stub.LastPath != "/v1/chat/completions" {
		t.Fatalf("the pinned path was changed: %s", stub.LastPath)
	}
	if stub.LastAuth != "Bearer "+testKeyValue {
		t.Fatalf("the key was not sent as a bearer header: %q", stub.LastAuth)
	}
	// The key must be in the HEADER and nowhere else.
	raw, _ := json.Marshal(stub.LastBody)
	if strings.Contains(string(raw), testKeyValue) {
		t.Fatal("the credential appears in the request body")
	}
	if stub.LastBody["model"] != "test-model" {
		t.Fatalf("model: %v", stub.LastBody["model"])
	}
	if stub.LastBody["temperature"] != float64(0) {
		t.Fatalf("a trading decision must not be sampled at temperature %v", stub.LastBody["temperature"])
	}
	// The user message is the brief's JSON, and it must NOT carry our internal
	// request identity.
	msgs, ok := stub.LastBody["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("messages: %v", stub.LastBody["messages"])
	}
	user := msgs[1].(map[string]any)["content"].(string)
	for _, leak := range []string{b.Context.RequestID, b.Context.SessionID, "request_id", "session_id"} {
		if leak != "" && strings.Contains(user, leak) {
			t.Fatalf("the brief sent to the provider leaked %q", leak)
		}
	}
	if !strings.Contains(user, "last_close") && !strings.Contains(user, "symbol") {
		t.Fatalf("the brief does not look like the market brief: %s", user[:min(200, len(user))])
	}
	system := msgs[0].(map[string]any)["content"].(string)
	if !strings.Contains(system, "ONE JSON object") {
		t.Fatalf("the system prompt does not state the contract: %s", system)
	}
}

func TestTheAnthropicRequestUsesItsOwnHeadersAndVersion(t *testing.T) {
	stub := newProviderStub(t, `{"content":[{"type":"text","text":"{\"action\":\"SHORT\",`+
		`\"confidence\":0.6}"}],"stop_reason":"end_turn","usage":{"input_tokens":90,"output_tokens":20}}`)
	t.Setenv(testKeyEnv, testKeyValue)
	p, err := newHTTPProviderForTestBase(stub.srv.URL, "claude", ProviderAnthropic, "test-model", testKeyEnv)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	out, err := p.ProposeEntry(context.Background(), testBrief(t))
	if err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	if out.Action != "SHORT" || out.Confidence != 0.6 {
		t.Fatalf("the answer was not parsed: %+v", out)
	}
	if !out.UsageReported || out.TokensUsed != 110 {
		t.Fatalf("usage: reported=%t tokens=%d", out.UsageReported, out.TokensUsed)
	}
	if stub.LastPath != "/v1/messages" {
		t.Fatalf("the pinned path was changed: %s", stub.LastPath)
	}
	if stub.LastXKey != testKeyValue {
		t.Fatalf("the key was not sent in x-api-key: %q", stub.LastXKey)
	}
	if stub.LastAuth != "" {
		t.Fatalf("an Anthropic call must not also send an Authorization header: %q", stub.LastAuth)
	}
	if stub.LastVer != anthropicAPIVersion {
		t.Fatalf("anthropic-version: %q", stub.LastVer)
	}
}

func TestAnAnswerWithNoUsageBlockIsUnknownSpendNotFreeSpend(t *testing.T) {
	stub := newProviderStub(t, openAIReply(`{"action":"NO_TRADE","confidence":0.2}`, ""))
	t.Setenv(testKeyEnv, testKeyValue)
	p, err := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "m", testKeyEnv)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	out, err := p.ProposeEntry(context.Background(), testBrief(t))
	if err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	if out.UsageReported {
		t.Fatal("a missing usage block must NOT be reported as known usage")
	}
	if out.UsageKnown() {
		t.Fatal("usage with no report must not be treated as known")
	}
	if out.TokensUsed != 0 {
		t.Fatalf("an unknown spend must not be invented as %d tokens", out.TokensUsed)
	}
	// And a zero-usage block IS a report of zero, which is a different thing.
	stub.Reply = openAIReply(`{"action":"NO_TRADE","confidence":0.2}`, `{"total_tokens":0}`)
	out, err = p.ProposeEntry(context.Background(), testBrief(t))
	if err != nil {
		t.Fatalf("the call failed: %v", err)
	}
	if !out.UsageReported {
		t.Fatal("an explicit usage block of zero is still a report")
	}
}

func TestTheStrictSchemaRefusesEverythingThatIsNotTheContract(t *testing.T) {
	cases := map[string]string{
		"prose around the JSON":      "Here is my answer: {\"action\":\"LONG\",\"confidence\":0.7}",
		"a markdown fence":           "```json\n{\"action\":\"LONG\",\"confidence\":0.7}\n```",
		"an unknown field":           `{"action":"LONG","confidence":0.7,"leverage":50}`,
		"two objects":                `{"action":"LONG","confidence":0.7} {"action":"SHORT","confidence":0.9}`,
		"no action":                  `{"confidence":0.7}`,
		"no confidence":              `{"action":"LONG"}`,
		"an empty action":            `{"action":"   ","confidence":0.7}`,
		"an empty answer":            "",
		"a bare keyword":             "LONG",
		"a JSON array":               `[{"action":"LONG","confidence":0.7}]`,
		"a confidence that is text":  `{"action":"LONG","confidence":"high"}`,
		"prose that mentions a side": "I would go LONG here with high confidence.",
	}
	for name, content := range cases {
		stub := newProviderStub(t, openAIReply(content, `{"total_tokens":10}`))
		t.Setenv(testKeyEnv, testKeyValue)
		p, err := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "m", testKeyEnv)
		if err != nil {
			t.Fatalf("building the provider failed: %v", err)
		}
		if _, err := p.ProposeEntry(context.Background(), testBrief(t)); !errors.Is(err, ErrProviderSchema) {
			t.Fatalf("%s was not refused by the schema: %v", name, err)
		}
	}
	// A valid answer still passes, so the strictness is not simply refusing
	// everything.
	stub := newProviderStub(t, openAIReply(`{"action":"NO_TRADE","confidence":0.1,"rationale":"flat"}`,
		`{"total_tokens":5}`))
	t.Setenv(testKeyEnv, testKeyValue)
	p, err := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "m", testKeyEnv)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	if _, err := p.ProposeEntry(context.Background(), testBrief(t)); err != nil {
		t.Fatalf("a contract-shaped answer was refused: %v", err)
	}
}

func TestATruncatedAnswerIsRefusedEvenThoughItParses(t *testing.T) {
	// The JSON is complete, but the provider says it stopped at the limit: what
	// is missing cannot be known, so the answer is not usable.
	stub := newProviderStub(t, `{"choices":[{"message":{"content":"{\"action\":\"LONG\",`+
		`\"confidence\":0.7}"},"finish_reason":"length"}],"usage":{"total_tokens":400}}`)
	t.Setenv(testKeyEnv, testKeyValue)
	p, err := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "m", testKeyEnv)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	out, err := p.ProposeEntry(context.Background(), testBrief(t))
	if !errors.Is(err, ErrProviderSchema) {
		t.Fatalf("a truncated answer was accepted: %v", err)
	}
	// The usage is still reported, because a truncated answer was still billed.
	if !out.UsageReported || out.TokensUsed != 400 {
		t.Fatalf("a refused answer must still report what it cost: %+v", out)
	}

	stub.Reply = `{"content":[{"type":"text","text":"{\"action\":\"LONG\",\"confidence\":0.7}"}],` +
		`"stop_reason":"max_tokens","usage":{"input_tokens":10,"output_tokens":390}}`
	q, err := newHTTPProviderForTestBase(stub.srv.URL, "claude", ProviderAnthropic, "m", testKeyEnv)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	out, err = q.ProposeEntry(context.Background(), testBrief(t))
	if !errors.Is(err, ErrProviderSchema) {
		t.Fatalf("a truncated Anthropic answer was accepted: %v", err)
	}
	if !out.UsageReported || out.TokensUsed != 400 {
		t.Fatalf("a refused Anthropic answer must still report its cost: %+v", out)
	}
}

func TestAProviderFailureIsReducedToAClassAndNeverLeaksTheCredential(t *testing.T) {
	stub := newProviderStub(t, `{"error":{"message":"invalid api key `+testKeyValue+`"}}`)
	stub.Status = http.StatusUnauthorized
	t.Setenv(testKeyEnv, testKeyValue)
	p, err := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "m", testKeyEnv)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	_, err = p.ProposeEntry(context.Background(), testBrief(t))
	if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("an HTTP failure produced %v", err)
	}
	if strings.Contains(err.Error(), testKeyValue) {
		t.Fatalf("the error leaked the credential: %v", err)
	}

	// A transport failure: the server is gone. The error must not carry the URL
	// or the headers.
	stub.srv.Close()
	_, err = p.ProposeEntry(context.Background(), testBrief(t))
	if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("a transport failure produced %v", err)
	}
	if strings.Contains(err.Error(), testKeyValue) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("the transport error leaked the destination or the credential: %v", err)
	}
}

func TestAnOversizedProviderAnswerIsRefused(t *testing.T) {
	stub := newProviderStub(t, "")
	stub.ReplyBytes = []byte(`{"choices":[{"message":{"content":"` +
		strings.Repeat("a", maxProviderBodyBytes+100) + `"}}]}`)
	t.Setenv(testKeyEnv, testKeyValue)
	p, err := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "m", testKeyEnv)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	if _, err := p.ProposeEntry(context.Background(), testBrief(t)); !errors.Is(err,
		ErrProviderUnavailable) {
		t.Fatalf("an oversized answer produced %v", err)
	}
}

func TestAManagementCallWithoutTheOpenPositionIsRefusedBeforeTheRequest(t *testing.T) {
	stub := newProviderStub(t, openAIReply(`{"action":"HOLD","confidence":0.5}`, `{"total_tokens":10}`))
	t.Setenv(testKeyEnv, testKeyValue)
	p, err := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "m", testKeyEnv)
	if err != nil {
		t.Fatalf("building the provider failed: %v", err)
	}
	b := testBrief(t)
	if b.OpenPosition != nil {
		t.Fatal("an entry brief must not carry an open position")
	}
	if _, err := p.ReviewPosition(context.Background(), b); !errors.Is(err, ErrProposalInvalid) {
		t.Fatalf("a management call with no position produced %v", err)
	}
	if stub.Calls != 0 {
		t.Fatalf("%d requests were made for a management call with no position", stub.Calls)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
