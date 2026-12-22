package mvp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// THE SINGLE-PROCESS SERVICE LIFECYCLE (R2-A).
//
// r2 had a composition and no process: the compiled command refused every run
// without -loopback, so no binding could ever be loaded, no recording target
// opened and no interaction listener served. RunService is the one lifecycle
// both the production entrypoint and the loopback-dependency E2E use: an
// interaction listener with bounded IO, serving concurrently with the
// serialized runtime loop, and an ordered shutdown.
//
// Shutdown order and its exposure consequence: the listener stops accepting
// first and in-flight commands are given a bounded grace; then the runtime
// loop is cancelled. Shutdown does NOT flatten a protected position: the hard
// stop rests at the venue, a restart begins STOPPED, and recovery (R2-D)
// resolves anything left in flight before an entry is admitted. r4 (R3-01):
// the cycle in flight finishes its protective work, and the loop's final
// safety pass protects (or, on a terminal refusal, flattens) a fill that
// arrived during shutdown. A shutdown that cannot prove the exposure covered
// returns ErrShutdownExposureUnresolved, never a clean exit.
//
// r5 (R4-01): three responsibilities, three signals. r4 detached the loop from
// ctx and cancelled it only AFTER the listener drained, so for the whole grace
// the runtime still admitted entries; an entry, stop and take-profit were sent
// after the shutdown signal. Now:
//
//  1. ADMISSION BARRIER — the instant shutdown begins (ctx ended, the listener
//     failed or the loop returned), the admission signal carried in the loop
//     context is closed, BEFORE the listener drains and (r6, R5-01) before any
//     log, callback or write that could block. Every entry gate reads it
//     synchronously, and a delayed /start is refused, so nothing reopens it.
//  2. CYCLE CANCELLATION — after the bounded drain the loop context is
//     cancelled, ending the cycle loop between cycles. During the drain the
//     cycles keep managing exposure (protect, exit, flatten); only entries are
//     closed.
//  3. SAFETY COMPLETION — the runtime's final pass runs on its own bounded
//     context (SafetyBound) for ACK recording, reconciliation, protection and
//     flatten, and reports ErrShutdownExposureUnresolved when it cannot prove
//     the exposure covered.

// Interaction listener bounds.
const (
	serviceReadHeaderTimeout = 2 * time.Second
	serviceReadTimeout       = 3 * time.Second
	serviceWriteTimeout      = 5 * time.Second
	serviceIdleTimeout       = 30 * time.Second
	serviceMaxHeaderBytes    = 8 << 10
	serviceMaxBodyBytes      = 64 << 10
	DefaultShutdownGrace     = 5 * time.Second
)

// ErrServiceDisabled is the refusal of a service whose switches are not all on.
var ErrServiceDisabled = errors.New("mvp: the Demo service is disabled")

// NewInteractionServer wraps a handler in an HTTP server with bounded reads,
// writes, idle time, header size and body size. Only POST /interactions is
// routed; everything else is 404.
func NewInteractionServer(h http.Handler) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/interactions", http.MaxBytesHandler(h, serviceMaxBodyBytes))
	return &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: serviceReadHeaderTimeout,
		ReadTimeout:       serviceReadTimeout,
		WriteTimeout:      serviceWriteTimeout,
		IdleTimeout:       serviceIdleTimeout,
		MaxHeaderBytes:    serviceMaxHeaderBytes,
	}
}

// ServiceOptions are the parts of one running process.
type ServiceOptions struct {
	Handler  http.Handler
	Listener net.Listener
	// Loop runs the runtime until its context ends.
	Loop          func(ctx context.Context) error
	ShutdownGrace time.Duration
	// SafetyBound is how long the loop may take, after the grace, to finish
	// its protective work: the cycle in flight plus the final safety pass.
	// Zero means DefaultShutdownSafetyBound.
	SafetyBound time.Duration
	// OnReady is called once the listener is serving.
	OnReady func(addr string)
	Logf    func(format string, args ...any)
}

// admissionKey carries the service admission signal in the loop context.
type admissionKey struct{}

// admissionDone returns the admission signal carried by ctx, or nil.
func admissionDone(ctx context.Context) <-chan struct{} {
	if ctx == nil {
		return nil
	}
	if d, ok := ctx.Value(admissionKey{}).(<-chan struct{}); ok {
		return d
	}
	return nil
}

// RunService serves the listener and the runtime loop until ctx ends or either
// fails, then shuts both down in order.
func RunService(ctx context.Context, o ServiceOptions) error {
	if o.Handler == nil || o.Listener == nil || o.Loop == nil {
		return ErrConfigInvalid
	}
	grace := o.ShutdownGrace
	if grace <= 0 {
		grace = DefaultShutdownGrace
	}
	safety := o.SafetyBound
	if safety <= 0 {
		safety = DefaultShutdownSafetyBound
	}
	logf := o.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	// THE ADMISSION BARRIER CLOSES BEFORE ANYTHING THAT CAN BLOCK (r6, R5-01).
	//
	// r5 closed it after the select, but the ctx branch first called Logf,
	// which is synchronous (the CLI writes stderr synchronously): with the log
	// write blocked, a NEW /start and every entry gate ran after the service
	// had observed shutdown. Now the barrier is closed, synchronously, as the
	// FIRST action of every shutdown cause, before any log, callback, write or
	// drain:
	//   - ctx ended: by context.AfterFunc the instant ctx ends, even while this
	//     goroutine is still inside OnReady or a log call, and again as the
	//     first statement of the select branch;
	//   - listener failed / loop returned: by the goroutine that observed it,
	//     before it hands the cause over, and again first in the branch.
	// Closing is idempotent and concurrency-safe. Cause errors, the drain, the
	// loop bound and the independently bounded safety pass are unchanged.
	admission := make(chan struct{})
	var admissionOnce sync.Once
	closeAdmission := func() { admissionOnce.Do(func() { close(admission) }) }
	defer closeAdmission()
	stopWatch := context.AfterFunc(ctx, closeAdmission)
	defer stopWatch()

	srv := NewInteractionServer(o.Handler)
	srvErr := make(chan error, 1)
	go func() {
		err := srv.Serve(o.Listener)
		closeAdmission()
		srvErr <- err
	}()
	loopCtx, cancelLoop := context.WithCancel(
		context.WithValue(context.WithoutCancel(ctx), admissionKey{}, (<-chan struct{})(admission)))
	defer cancelLoop()
	loopErr := make(chan error, 1)
	go func() {
		err := o.Loop(loopCtx)
		closeAdmission()
		loopErr <- err
	}()
	if o.OnReady != nil {
		o.OnReady(o.Listener.Addr().String())
	}
	logf("service: listening on %s; runtime loop started", o.Listener.Addr())

	var first error
	loopDone := false
	select {
	case <-ctx.Done():
		closeAdmission()
		logf("service: shutdown requested")
	case err := <-srvErr:
		closeAdmission()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			first = fmt.Errorf("interaction listener: %w", err)
		}
	case err := <-loopErr:
		closeAdmission()
		loopDone = true
		if err != nil && !errors.Is(err, context.Canceled) {
			first = fmt.Errorf("runtime loop: %w", err)
		}
	}
	// 0. Entry admission is already closed (above); say so, then drain.
	logf("service: entry admission closed; draining interactions, exposure management stays active")
	// 1. Stop accepting commands; let in-flight ones finish within the grace.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	if err := srv.Shutdown(sctx); err != nil {
		_ = srv.Close()
	}
	cancel()
	// 2. Stop the runtime between cycles, bounded.
	cancelLoop()
	if !loopDone {
		select {
		case err := <-loopErr:
			if first == nil && err != nil && !errors.Is(err, context.Canceled) {
				first = fmt.Errorf("runtime loop: %w", err)
			}
		case <-time.After(grace + 2*safety):
			if first == nil {
				first = fmt.Errorf("%w: the runtime loop did not finish its protective work within the "+
					"shutdown bound", ErrShutdownExposureUnresolved)
			}
		}
	}
	logf("service: stopped")
	return first
}

// ValidateCycleInterval bounds the runtime cadence by the protection bound: a
// position cannot be re-checked less often than twice per allowed unprotected
// duration.
func ValidateCycleInterval(cfg *Config, interval time.Duration) error {
	if cfg == nil || cfg.Risk.FlattenPolicy == nil || cfg.Risk.FlattenPolicy.MaxUnprotectedDuration == nil {
		return ErrConfigInvalid
	}
	limit := *cfg.Risk.FlattenPolicy.MaxUnprotectedDuration / 2
	if interval < time.Second || interval > limit {
		return fmt.Errorf("mvp: the cycle interval %s must be between 1s and half of max_unprotected_duration (%s)",
			interval, limit)
	}
	return nil
}

// ValidateLoopbackListen refuses a listen address that is not loopback. HTTPS
// ingress for Discord is an Owner-provided terminator in front of this
// listener; this process never binds a public interface itself.
func ValidateLoopbackListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("mvp: unusable listen address %q", addr)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("mvp: the listen address %q is not a loopback address", addr)
	}
	return nil
}

// ServiceBindings are the Owner-approved references a production run binds.
// They hold NAMES of environment variables, never secret values.
type ServiceBindings struct {
	Listen        string        `json:"listen"`
	CycleInterval string        `json:"cycle_interval"`
	Recording     BindingTarget `json:"recording"`
	GPT           BindingModel  `json:"gpt"`
	Claude        BindingModel  `json:"claude"`
}

// BindingTarget is the pinned recording target and the env var holding its DSN.
type BindingTarget struct {
	Host     string `json:"host"`
	Database string `json:"database"`
	Role     string `json:"role"`
	Port     uint16 `json:"port"`
	DSNEnv   string `json:"dsn_env"`
}

// BindingModel is one provider model binding.
type BindingModel struct {
	Model          string  `json:"model"`
	KeyEnv         string  `json:"key_env"`
	MaxUSDPerToken float64 `json:"max_usd_per_token"`
}

// LoadServiceBindings reads and validates a bindings file. Unknown fields are
// refused, and so is any field that looks like an inline secret.
//
// requireModelMetadata gates the GPT/Claude model/key-env/max-usd-per-token
// check: a production serve composed with ai.async_subscription enabled
// (AsyncSubscriptionEnabled) never constructs a paid HTTPProvider for either
// name, so mandating that legacy metadata for a subscription-only serve
// would only force an unused, meaningless paid-provider binding to be filled
// in. A legacy (non-async) serve still requires it exactly as before.
func LoadServiceBindings(path string, requireModelMetadata bool) (ServiceBindings, time.Duration, error) {
	var b ServiceBindings
	raw, err := os.ReadFile(path)
	if err != nil {
		return b, 0, fmt.Errorf("mvp: the bindings file cannot be read: %w", err)
	}
	if len(raw) > 64<<10 {
		return b, 0, errors.New("mvp: the bindings file is too large")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return b, 0, fmt.Errorf("mvp: the bindings file is invalid: %w", err)
	}
	interval, err := time.ParseDuration(b.CycleInterval)
	if err != nil {
		return b, 0, errors.New("mvp: bindings cycle_interval is not a duration")
	}
	if err := ValidateLoopbackListen(b.Listen); err != nil {
		return b, 0, err
	}
	r := b.Recording
	if r.Host == "" || r.Database == "" || r.Role == "" || r.Port == 0 || !envName(r.DSNEnv) {
		return b, 0, errors.New("mvp: the recording binding is incomplete")
	}
	if requireModelMetadata {
		for _, m := range []BindingModel{b.GPT, b.Claude} {
			if m.Model == "" || !envName(m.KeyEnv) || m.MaxUSDPerToken <= 0 || isNaNOrInf(m.MaxUSDPerToken) {
				return b, 0, errors.New("mvp: a model binding is incomplete")
			}
		}
	}
	return b, interval, nil
}

func envName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c == '_' || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

// ServiceSwitchesOn checks every OFFLINE switch before any I/O: the policy
// trading switch, the providers switch, the interaction transport switch and
// the operator approval in the environment. Each must be on independently.
//
// ai.providers_enabled is required UNLESS ai.async_subscription is enabled:
// an AsyncCallbackAdapter never calls a paid provider, so a subscription-
// only serve must not be forced to also opt into real-provider calls it
// never makes.
func ServiceSwitchesOn(cfg *Config, operatorApproved bool) error {
	var off []string
	if cfg.TradingEnabled == nil || !*cfg.TradingEnabled {
		off = append(off, "trading_enabled is false")
	}
	if (cfg.AI.ProvidersEnabled == nil || !*cfg.AI.ProvidersEnabled) && !AsyncSubscriptionEnabled(cfg) && !RuleBasedEnabled(cfg) {
		off = append(off, "ai.providers_enabled is false (and neither ai.async_subscription nor rule mode is enabled)")
	}
	if cfg.Discord.InteractionsEnabled == nil || !*cfg.Discord.InteractionsEnabled {
		off = append(off, "discord.interactions_enabled is false")
	}
	if !operatorApproved {
		off = append(off, "the operator execution approval is absent from the environment")
	}
	if len(off) > 0 {
		return fmt.Errorf("%w: %s", ErrServiceDisabled, strings.Join(off, "; "))
	}
	return nil
}
