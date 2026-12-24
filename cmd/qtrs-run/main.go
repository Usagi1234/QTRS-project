// Command qtrs-run starts the rule-based Demo bot and keeps it running. It is
// the portable form of start.sh, for a computer without Go or bash.
//
// It reads settings from .env beside it, refreshes the exchange rate if the
// policy uses one, starts qtrs-demo and starts it again until the run state says EXIT. Ctrl-C ends both.
//
// With -resume (used at Windows login) the bot trades on by itself if it was
// trading when it last ended. Without it, or after /stop or a limit, it waits
// for /start.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var required = []string{"BINANCE_DEMO_API_KEY", "BINANCE_DEMO_SECRET_KEY", "NEON_DATABASE_URL",
	"DISCORD_WEBHOOK_URL", "DISCORD_PUBLIC_KEY", "QTRS_DEMO_EXECUTION_ENABLED"}

// optional settings are passed on when present. Without the bot token, notices
// go out through the webhook, which cannot carry buttons.
var optional = []string{"DISCORD_BOT_TOKEN"}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "qtrs-run:", err)
		os.Exit(1)
	}
}

func run() error {
	resume := flag.Bool("resume", false, "trade on if the bot was trading when it last ended")
	flag.Parse()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	env, err := readEnv(filepath.Join(dir, ".env"))
	if err != nil {
		return err
	}
	if err := checkEnv(env); err != nil {
		return err
	}
	var bind struct {
		Listen string `json:"listen"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "bindings.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &bind); err != nil {
		return fmt.Errorf("bindings.json: %w", err)
	}
	ln, err := net.Listen("tcp", bind.Listen)
	if err != nil {
		return fmt.Errorf("the bot already runs on this computer, or %s is in use: %w", bind.Listen, err)
	}
	_ = ln.Close()

	policy, err := os.ReadFile(filepath.Join(dir, "session.yaml"))
	if err != nil {
		return err
	}
	first := "IDLE"
	if *resume && wasTrading(filepath.Join(dir, "runs"), policy) {
		first = "RUN"
	}
	rundir := filepath.Join(dir, "runs", time.Now().UTC().Format("20060102T150405Z"))
	if err := os.MkdirAll(rundir, 0o700); err != nil {
		return err
	}
	cfg, state := filepath.Join(rundir, "session.yaml"), filepath.Join(rundir, "run_state")
	if err := errors.Join(os.WriteFile(cfg, policy, 0o600), os.WriteFile(state, []byte(first+"\n"), 0o600)); err != nil {
		return err
	}
	bot := filepath.Join(dir, "qtrs-demo")
	if runtime.GOOS == "windows" {
		bot += ".exe"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	keepAwake()
	// The window's text is also kept in a file, so a problem can be looked into
	// after the window is closed. The bot prints no secrets.
	logFile, err := os.OpenFile(filepath.Join(rundir, "bot.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	console = io.MultiWriter(os.Stdout, logFile)

	delay := 5 * time.Second
	for {
		if fxLine.Match(policy) { // capital set in USD needs no rate
			refreshFX(ctx, cfg)
		}
		if ctx.Err() != nil {
			break
		}
		began := time.Now()
		cmd := exec.Command(bot, "serve", "-config", cfg, "-bindings", filepath.Join(dir, "bindings.json"),
			"-gap-journal", filepath.Join(rundir, "recording_gaps.jsonl"), "-run-state", state,
			// Kept across runs: it holds the daily AI call count and the score.
			"-advisor-journal", filepath.Join(dir, "ai_proposals.jsonl"), "-activate-demo")
		cmd.Stdout, cmd.Stderr, cmd.Env = console, console, merge(os.Environ(), env)
		if err := cmd.Start(); err != nil {
			return err
		}
		say("bot started (state %s). To end it: /stop in Discord, wait for position 0, then Ctrl-C here", readState(state))
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err = <-done:
		case <-ctx.Done():
			// On Windows Ctrl-C already reached the bot through the console, and
			// it needs time to leave the account safe.
			if runtime.GOOS != "windows" {
				_ = cmd.Process.Signal(syscall.SIGTERM)
			}
			err = <-done
		}
		say("bot ended (%v), state %s", err, readState(state))
		if ctx.Err() != nil || readState(state) == "EXIT" {
			break
		}
		if time.Since(began) < 5*time.Minute {
			delay = min(2*delay, time.Minute)
		} else {
			delay = 5 * time.Second
		}
		say("restarting in %s", delay)
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	say("ended; records are in %s", rundir)
	return nil
}

var console io.Writer = os.Stdout

func say(f string, a ...any) {
	fmt.Fprintf(console, "%s qtrs-run: %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(f, a...))
}

// wasTrading reports whether the newest run was trading, under this same
// policy, when it ended. A new policy waits for the Owner's /start.
func wasTrading(runs string, policy []byte) bool {
	all, err := os.ReadDir(runs) // sorted by name, which is the start time
	if err != nil {
		return false
	}
	for i := len(all) - 1; i >= 0; i-- {
		if !all[i].IsDir() {
			continue
		}
		last := filepath.Join(runs, all[i].Name())
		used, err := os.ReadFile(filepath.Join(last, "session.yaml"))
		if err != nil || !bytes.Equal(fxLine.ReplaceAll(used, nil), fxLine.ReplaceAll(policy, nil)) {
			return false
		}
		intent := readState(filepath.Join(last, "run_intent"))
		if intent == "" { // the bot was cut off before it wrote one
			intent = readState(filepath.Join(last, "run_state"))
		}
		return intent == "RUN"
	}
	return false
}

func readState(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// readEnv reads KEY=VALUE lines. Errors name a line, never its content.
func readEnv(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the settings file .env is missing beside the program: %w", err)
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			return nil, fmt.Errorf(".env line %d is not KEY=VALUE", n)
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, sc.Err()
}

func checkEnv(env map[string]string) error {
	var missing []string
	for _, k := range required {
		if env[k] == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("fill these in .env first: %s", strings.Join(missing, ", "))
	}
	return nil
}

// merge passes only the settings the bot needs from .env.
func merge(base []string, env map[string]string) []string {
	out := append([]string{}, base...)
	for _, k := range required {
		out = append(out, k+"="+env[k])
	}
	for _, k := range optional {
		if env[k] != "" {
			out = append(out, k+"="+env[k])
		}
	}
	return out
}

const fxSource = "https://open.er-api.com/v6/latest/USD"

func refreshFX(ctx context.Context, path string) {
	rate, updated, err := fetchFX(ctx)
	if err == nil {
		var text []byte
		if text, err = os.ReadFile(path); err == nil {
			if text, err = applyFX(text, rate, updated, time.Now().UTC()); err == nil {
				err = os.WriteFile(path, text, 0o600)
			}
		}
	}
	if err != nil {
		say("exchange rate NOT refreshed (%v); the previous one stays", err)
		return
	}
	say("exchange rate %.4f THB/USD", rate)
}

func fetchFX(ctx context.Context) (float64, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fxSource, nil)
	if err != nil {
		return 0, time.Time{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, time.Time{}, err
	}
	defer resp.Body.Close()
	var d struct {
		Result  string             `json:"result"`
		Updated int64              `json:"time_last_update_unix"`
		Rates   map[string]float64 `json:"rates"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&d); err != nil {
		return 0, time.Time{}, err
	}
	if d.Result != "success" {
		return 0, time.Time{}, errors.New("the source reported a failure")
	}
	return d.Rates["THB"], time.Unix(d.Updated, 0).UTC(), nil
}

var fxLine = regexp.MustCompile(`(?m)^    fx_rate_(thb_per_usd|observed_at_utc|source): .*$`)

// applyFX replaces the three rate lines, and refuses an implausible rate.
func applyFX(text []byte, rate float64, updated, now time.Time) ([]byte, error) {
	m := regexp.MustCompile(`(?m)^    fx_rate_thb_per_usd: ([0-9.]+)`).FindSubmatch(text)
	if m == nil || len(fxLine.FindAll(text, -1)) != 3 {
		return nil, errors.New("the rate lines were not found")
	}
	old, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil {
		return nil, err
	}
	if !(math.Abs(rate/old-1) <= 0.10) || now.Sub(updated) > 48*time.Hour {
		return nil, errors.New("implausible or old rate")
	}
	return fxLine.ReplaceAllFunc(text, func(l []byte) []byte {
		switch s := string(l); {
		case strings.Contains(s, "thb_per_usd:"):
			return []byte("    fx_rate_thb_per_usd: " + strconv.FormatFloat(rate, 'f', -1, 64))
		case strings.Contains(s, "observed_at_utc:"):
			return []byte("    fx_rate_observed_at_utc: " + now.Format(time.RFC3339))
		}
		return []byte(fmt.Sprintf(`    fx_rate_source: "%s (source data as of %s)"`, fxSource, updated.Format(time.RFC3339)))
	}), nil
}
