package mvp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The advisor's model is reached through the Claude Code program that is
// installed and signed in on this computer, so it uses the Owner's Claude plan
// and needs no API key. The program is started once per question with every
// tool, setting and extension off: it can only answer with text.

// claudeEnv lists what the program may inherit. The bot's own environment
// holds exchange, database and Discord secrets, and an ANTHROPIC_API_KEY there
// would silently bill an API account, so everything else is withheld.
var claudeEnv = []string{"PATH", "PATHEXT", "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "TEMP", "TMP", "TMPDIR",
	"USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "PROGRAMDATA", "HOME", "USER", "USERNAME", "LANG"}

func filteredClaudeEnv(env []string) []string {
	out := []string{"DISABLE_AUTOUPDATER=1"}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		for _, allowed := range claudeEnv {
			if strings.EqualFold(k, allowed) {
				out = append(out, kv)
				break
			}
		}
	}
	return out
}

func claudeArgs(model, system, schema string) []string {
	return []string{"-p", "--model", model, "--effort", "medium", "--system-prompt", system, "--json-schema", schema,
		"--tools", "", "--safe-mode", "--strict-mcp-config", "--setting-sources", "", "--disable-slash-commands",
		"--no-session-persistence", "--output-format", "stream-json", "--verbose"}
}

// claudeAnswer is one finished question.
type claudeAnswer struct {
	Text string
	// EstUSD is the program's own estimate at API prices. On a plan it is not
	// charged; it only shows how large a question is.
	EstUSD float64
	// Quota is the plan's state as reported, for the journal.
	Quota string
	// Billed means the question was NOT covered by the plan's allowance.
	Billed bool
}

var errClaudeQuota = fmt.Errorf("%w: the Claude plan's allowance is used up", errAdvisor)

// findClaude also looks in the installer's own folder, which a process started
// before the installation does not have in PATH.
func findClaude() (string, error) {
	if p, err := exec.LookPath("claude"); err == nil {
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		if p, err := exec.LookPath(filepath.Join(home, ".local", "bin", "claude")); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: Claude Code is not installed", errAdvisor)
}

// askClaude runs one question. No error carries the program's output.
func askClaude(ctx context.Context, timeout time.Duration, model, system, user, schema string) (claudeAnswer, error) {
	bin, err := findClaude()
	if err != nil {
		return claudeAnswer{}, err
	}
	// An empty folder, away from .env and the project files.
	dir := filepath.Join(os.TempDir(), "qtrs-ai-work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return claudeAnswer{}, fmt.Errorf("%w: no work folder", errAdvisor)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, claudeArgs(model, system, schema)...)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, filteredClaudeEnv(os.Environ()), strings.NewReader(user)
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return claudeAnswer{}, fmt.Errorf("%w: Claude Code did not answer in time", errAdvisor)
	}
	if p := os.Getenv("QTRS_TEST_CLAUDE_TRACE"); p != "" {
		_ = os.WriteFile(p, out.Bytes(), 0o600)
	}
	ans, err := parseClaude(out.Bytes())
	if err == nil && runErr != nil {
		err = fmt.Errorf("%w: Claude Code ended with an error", errAdvisor)
	}
	return ans, err
}

// parseClaude reads the program's event lines. Unknown events are ignored.
func parseClaude(raw []byte) (claudeAnswer, error) {
	var ans claudeAnswer
	err := errors.New("no result")
	rejected := false
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var e struct {
			Type      string `json:"type"`
			Subtype   string `json:"subtype"`
			KeySource string `json:"apiKeySource"`
			Limit     struct {
				Status  string `json:"status"`
				Type    string `json:"rateLimitType"`
				Overage bool   `json:"isUsingOverage"`
			} `json:"rate_limit_info"`
			IsError    bool            `json:"is_error"`
			Structured json.RawMessage `json:"structured_output"`
			CostUSD    float64         `json:"total_cost_usd"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		switch e.Type {
		case "system":
			if e.Subtype == "init" && e.KeySource != "" && e.KeySource != "none" {
				ans.Billed = true
			}
		case "rate_limit_event":
			ans.Quota = clipRunes(e.Limit.Type+" "+e.Limit.Status, 60)
			ans.Billed = ans.Billed || e.Limit.Overage
			rejected = e.Limit.Status == "rejected" && !e.Limit.Overage
		case "result":
			ans.EstUSD, ans.Text = e.CostUSD, string(e.Structured)
			switch {
			case e.IsError:
				err = fmt.Errorf("%w: Claude Code reported a failure (%s)", errAdvisor, clipRunes(redact(e.Subtype), 40))
			case len(e.Structured) == 0 || ans.Text == "null":
				err = fmt.Errorf("%w: the answer has no structured output", errAdvisor)
			default:
				err = nil
			}
		}
	}
	if err != nil && rejected {
		return ans, errClaudeQuota
	}
	if err != nil && !errors.Is(err, errAdvisor) {
		return ans, fmt.Errorf("%w: Claude Code gave no result; it may be signed out", errAdvisor)
	}
	return ans, err
}
