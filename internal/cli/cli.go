// Package cli implements the ee-tunnel command-line interface.
//
// Subcommands:
//
//	ee-tunnel pair <refresh-token> [--server URL] [--engine KIND=URL]... [--label NAME]
//	ee-tunnel                 (default: connect and run)
//	ee-tunnel status
//	ee-tunnel unpair
//	ee-tunnel version
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/TOT-Concept/ee-tunnel/internal/auth"
	"github.com/TOT-Concept/ee-tunnel/internal/config"
	"github.com/TOT-Concept/ee-tunnel/internal/engines"
	"github.com/TOT-Concept/ee-tunnel/internal/framing"
	"github.com/TOT-Concept/ee-tunnel/internal/proxy"
	"github.com/TOT-Concept/ee-tunnel/internal/tunnel"
)

// Version aliases the tunnel package's constant (single source of truth, so the
// hello-frame agent string can never drift from the CLI banner again).
const Version = tunnel.Version

// Run dispatches to the appropriate subcommand. Returns the process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	logger := log.New(stderr, "", log.LstdFlags)

	if len(args) == 0 {
		return cmdConnect(stdout, stderr, logger)
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "pair":
		return cmdPair(rest, stdout, stderr)
	case "status":
		return cmdStatus(stdout, stderr)
	case "unpair":
		return cmdUnpair(stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "ee-tunnel", Version)
		return 0
	case "help", "--help", "-h":
		printHelp(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", cmd)
		printHelp(stderr)
		return 2
	}
}

func printHelp(w io.Writer) {
	fmt.Fprintf(w, `ee-tunnel %s — open-source tunnel CLI for Entity Enricher

Source:   https://github.com/TOT-Concept/ee-tunnel
License:  MIT

Usage:
  ee-tunnel pair --server URL                  Pair via the browser (recommended)
  ee-tunnel pair --server URL <refresh-token>  Pair with an existing token
  ee-tunnel                                     Connect and serve (default)
  ee-tunnel status                              Show pairing state
  ee-tunnel unpair                              Forget the pairing on this device
  ee-tunnel version                             Print version

Pair flags:
  --server URL        Server base URL (e.g. https://entityenricher.ai)
  --engine KIND=URL   An engine on another port or machine; repeat for several.
                      KIND is one of: %s
  --label NAME        Label, only used for display in 'status'

Engines on their default port of this machine are found without --engine:
  Ollama 11434, llama.cpp 9931 or 8080, vLLM 8000, SGLang 30000,
  LM Studio 1234, Docker Model Runner 12434.

Environment:
  EE_TUNNEL_ENGINES   KIND=URL,KIND=URL — replaces the paired --engine list
                      at connect time
`, Version, strings.Join(engines.Kinds(), ", "))
}

func cmdPair(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server := fs.String("server", "", "Server base URL (e.g. https://entityenricher.ai)")
	var declared declaredFlag
	fs.Var(&declared, "engine", "An engine on another port or machine, KIND=URL (repeatable)")
	label := fs.String("label", "", "Label for this device (display only)")
	tokens, err := parseAnyOrder(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 2
	}

	serverURL := strings.TrimSpace(*server)
	if serverURL == "" {
		fmt.Fprintln(stderr, "pair: --server is required (e.g. --server https://entityenricher.ai)")
		return 2
	}

	c := auth.New(serverURL)

	// Branching pairing modes:
	//   ee-tunnel pair --server URL              → browser device-code flow
	//   ee-tunnel pair --server URL <refresh>    → direct paste of token
	if len(tokens) == 0 {
		return runDeviceCodePair(c, declared.strings(), *label, stdout, stderr)
	}
	if len(tokens) != 1 {
		fmt.Fprintln(stderr, "pair: takes one token at most")
		return 2
	}
	return runManualPair(c, tokens[0], declared.strings(), *label, stdout, stderr)
}

// parseAnyOrder reads the options placed before or after the arguments, and
// returns the arguments: the flag package stops at the first one, and the
// options that follow it would be ignored.
func parseAnyOrder(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// declaredFlag collects the repeated --engine KIND=URL options.
type declaredFlag []engines.Declared

func (d *declaredFlag) String() string { return strings.Join(d.strings(), ",") }

func (d *declaredFlag) Set(value string) error {
	e, err := engines.ParseDeclared(value)
	if err != nil {
		return err
	}
	*d = append(*d, e)
	return nil
}

func (d declaredFlag) strings() []string {
	out := make([]string, len(d))
	for i, e := range d {
		out[i] = e.String()
	}
	return out
}

// parseDeclared reads KIND=URL entries: the paired list, or EE_TUNNEL_ENGINES.
func parseDeclared(entries []string) ([]engines.Declared, error) {
	var out []engines.Declared
	for _, entry := range entries {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		d, err := engines.ParseDeclared(entry)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// declaredEngines is the paired --engine list, or EE_TUNNEL_ENGINES when set.
func declaredEngines(cfg *config.Config) ([]engines.Declared, error) {
	if v, ok := os.LookupEnv("EE_TUNNEL_ENGINES"); ok {
		d, err := parseDeclared(strings.Split(v, ","))
		if err != nil {
			return nil, fmt.Errorf("EE_TUNNEL_ENGINES: %w", err)
		}
		return d, nil
	}
	return parseDeclared(cfg.Engines)
}

func runManualPair(c *auth.Client, refreshToken string, declared []string, label string, stdout, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := c.Exchange(ctx, refreshToken); err != nil {
		fmt.Fprintf(stderr, "pair: failed to validate refresh token: %v\n", err)
		return 1
	}
	return persistPairing(c, refreshToken, declared, label, stdout, stderr)
}

func runDeviceCodePair(c *auth.Client, declared []string, label string, stdout, stderr io.Writer) int {
	startCtx, startCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer startCancel()

	dc, err := c.StartDeviceCode(startCtx, label)
	if err != nil {
		fmt.Fprintf(stderr, "pair: %v\n", err)
		return 1
	}

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Open this URL in your browser to confirm pairing:")
	fmt.Fprintln(stdout, "  ", dc.VerificationURIComplete)
	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "  Code: %s\n", dc.UserCode)
	fmt.Fprintln(stdout)

	if err := openInBrowser(dc.VerificationURIComplete); err != nil {
		fmt.Fprintln(stdout, "(Could not auto-open the browser. Open the URL above manually.)")
	}

	fmt.Fprintf(stdout, "Waiting for confirmation (expires in %ds)...\n", dc.ExpiresIn)

	interval := time.Duration(dc.Interval) * time.Second
	if interval < time.Second {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)

	for {
		if time.Now().After(deadline) {
			fmt.Fprintln(stderr, "pair: timed out waiting for confirmation")
			return 1
		}
		time.Sleep(interval)

		pollCtx, pollCancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err := c.PollDeviceCode(pollCtx, dc.DeviceCode)
		pollCancel()
		if err != nil {
			// Network blip; keep polling until the deadline.
			fmt.Fprintf(stderr, "  (poll error: %v — retrying)\n", err)
			continue
		}
		switch resp.Status {
		case "pending":
			continue
		case "ok":
			fmt.Fprintln(stdout, "✓ Confirmed.")
			return persistPairing(c, resp.RefreshToken, declared, label, stdout, stderr)
		case "cancelled":
			fmt.Fprintln(stderr, "pair: the user cancelled the pairing in the browser.")
			return 1
		case "expired":
			fmt.Fprintln(stderr, "pair: the pairing expired. Run 'ee-tunnel pair --server ...' again.")
			return 1
		case "not_found":
			fmt.Fprintln(stderr, "pair: server lost track of the pairing. Try again.")
			return 1
		default:
			fmt.Fprintf(stderr, "pair: unexpected poll status %q\n", resp.Status)
			return 1
		}
	}
}

func persistPairing(c *auth.Client, refreshToken string, declared []string, label string, stdout, stderr io.Writer) int {
	cfg := &config.Config{
		ServerURL: c.BaseURL,
		Label:     label,
		Engines:   declared,
	}
	// A re-pairing keeps the engines' ids, so their providers stay theirs.
	if previous, _, err := config.Load(); err == nil {
		cfg.EngineIDs = previous.EngineIDs
	}
	if err := config.Save(cfg, refreshToken); err != nil {
		fmt.Fprintf(stderr, "pair: save: %v\n", err)
		return 1
	}
	dir, _ := config.Path()
	fmt.Fprintf(stdout, "✓ Paired with %s\n", c.BaseURL)
	fmt.Fprintf(stdout, "  Credentials stored in %s\n", dir)
	fmt.Fprintf(stdout, "  Run 'ee-tunnel' to connect.\n")
	return 0
}

func cmdStatus(stdout, stderr io.Writer) int {
	cfg, refresh, err := config.Load()
	if errors.Is(err, config.ErrNotPaired) {
		fmt.Fprintln(stdout, "Not paired. Run 'ee-tunnel pair --server URL' to pair this device.")
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "status: %v\n", err)
		return 1
	}
	dir, _ := config.Path()
	fmt.Fprintf(stdout, "ee-tunnel %s\n", Version)
	fmt.Fprintf(stdout, "  state dir   %s\n", dir)
	fmt.Fprintf(stdout, "  server      %s\n", cfg.ServerURL)
	if cfg.Label != "" {
		fmt.Fprintf(stdout, "  label       %s\n", cfg.Label)
	}
	fmt.Fprintf(stdout, "  token len   %d (hidden)\n", len(refresh))

	declared, err := declaredEngines(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "status: %v\n", err)
		return 1
	}
	for _, d := range declared {
		fmt.Fprintf(stdout, "  declared    %s\n", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// The ids an engine found for the first time would get; not saved here.
	found, problems := engines.NewScanner().Scan(ctx, declared, engines.IDs(cfg.EngineIDs).Clone())
	if len(found) == 0 {
		fmt.Fprintln(stdout, "  engines     none answers now")
	}
	for _, e := range found {
		fmt.Fprintf(stdout, "  engine      %s\n", describe(e))
	}
	for _, p := range problems {
		fmt.Fprintf(stdout, "  warning     %s\n", p)
	}
	return 0
}

// describe renders an engine for the local log and status: its id, version
// and local URL.
func describe(e engines.Engine) string {
	out := e.ID
	if e.Version != "" {
		out += " " + e.Version
	}
	return out + " at " + e.URL
}

func cmdUnpair(stdout, stderr io.Writer) int {
	if err := config.Clear(); err != nil {
		fmt.Fprintf(stderr, "unpair: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "✓ This device is no longer paired.")
	fmt.Fprintln(stdout, "  To cut its access, also revoke the tunnel in the Entity Enricher UI.")
	return 0
}

// cmdConnect runs the data-plane loop until interrupted.
func cmdConnect(stdout, stderr io.Writer, logger *log.Logger) int {
	cfg, refresh, err := config.Load()
	if errors.Is(err, config.ErrNotPaired) {
		fmt.Fprintln(stderr, "ee-tunnel is not paired on this machine.")
		fmt.Fprintln(stderr, "Run 'ee-tunnel pair --server URL' first.")
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "connect: %v\n", err)
		return 1
	}

	declared, err := declaredEngines(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "connect: %v\n", err)
		return 1
	}

	logger.Printf("ee-tunnel %s connecting to %s", Version, cfg.ServerURL)

	// Set up Ctrl+C handling.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := runForever(ctx, cfg, refresh, declared, logger); err != nil &&
		!errors.Is(err, context.Canceled) {
		logger.Printf("fatal: %v", err)
		return 1
	}
	logger.Println("stopped.")
	return 0
}

// runForever keeps the tunnel up: dial, pump, on disconnect back off and redial.
func runForever(
	ctx context.Context,
	cfg *config.Config,
	refreshToken string,
	declared []engines.Declared,
	logger *log.Logger,
) error {
	authClient := auth.New(cfg.ServerURL)
	forwarder := proxy.New(logger)
	watcher := &engineWatcher{
		scanner: engines.NewScanner(), declared: declared, cfg: cfg,
		forwarder: forwarder, logger: logger,
	}
	backoff := newBackoff()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		connected, err := connectAndPump(ctx, authClient, refreshToken, forwarder, watcher, logger)
		if connected {
			// A successful connect resets the backoff so a transient blip
			// after hours of uptime doesn't queue up a 30-second wait.
			backoff.reset()
		}
		if errors.Is(err, context.Canceled) {
			return err
		}
		if isPermanent(err) {
			return err
		}
		wait := backoff.next()
		logger.Printf("disconnected: %v — retrying in %s", err, wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// connectAndPump returns (connected, err): connected is true once the WS dial
// + hello succeed, allowing the caller to reset its backoff.
func connectAndPump(
	ctx context.Context,
	authClient *auth.Client,
	refreshToken string,
	forwarder *proxy.Forwarder,
	watcher *engineWatcher,
	logger *log.Logger,
) (bool, error) {
	exchangeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	access, err := authClient.Exchange(exchangeCtx, refreshToken)
	if err != nil {
		// Distinguish 401 (revoked / rotated) — that's permanent.
		if strings.Contains(err.Error(), "401") {
			return false, permanentError{inner: err}
		}
		return false, err
	}

	conn, err := tunnel.Dial(ctx, authClient.WSURL(), access.AccessToken, logger)
	if err != nil {
		return false, err
	}
	defer conn.Close(websocket.StatusNormalClosure, "client exit")

	logger.Printf("connected ✓ tunnel ready")

	pumpCtx, pumpCancel := context.WithCancel(ctx)
	defer pumpCancel()

	// Pinger lives until the pump exits.
	go func() {
		_ = conn.Pinger(pumpCtx)
	}()
	// The engines go to the server now, then whenever they change.
	go watcher.run(pumpCtx, conn)

	for {
		frame, err := conn.Recv(pumpCtx)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusUnsupportedData {
				// The server speaks another version of the tunnel protocol.
				return true, permanentError{inner: fmt.Errorf(
					"the server refused this version of ee-tunnel (%w); install the latest one", err)}
			}
			return true, err
		}
		switch f := frame.(type) {
		case framing.Request:
			go forwarder.Handle(pumpCtx, f, conn)
		case framing.Cancel:
			// We rely on context cancellation only at the connection level for
			// v0.1. Per-request cancellation will be wired in v0.2.
			logger.Printf("cancel %s ignored (per-request cancel not yet implemented)", f.ID)
		case framing.Ping:
			_ = conn.Send(pumpCtx, framing.Pong{})
		case framing.Pong:
			// Heartbeat reply; nothing to do.
		case framing.ErrorFrame:
			logger.Printf("server error %s: %s", f.Code, f.Message)
		default:
			logger.Printf("unexpected frame: %T", frame)
		}
	}
}

// === engines =================================================================

// rescanInterval is how often the engines are looked for again, so an engine
// started, stopped, or given another model after the connection reaches the
// server without a reconnect.
const rescanInterval = 30 * time.Second

// engineWatcher scans the engines, keeps the forwarder's routes current and
// tells the server whenever what it announced has changed.
type engineWatcher struct {
	scanner  *engines.Scanner
	declared []engines.Declared
	// cfg keeps the ids given to the engines, saved whenever one is added.
	cfg       *config.Config
	forwarder *proxy.Forwarder
	logger    *log.Logger
}

func (w *engineWatcher) run(ctx context.Context, conn *tunnel.Conn) {
	sent := ""
	for {
		if w.cfg.EngineIDs == nil {
			w.cfg.EngineIDs = map[string]string{}
		}
		known := engines.IDs(w.cfg.EngineIDs).Clone()
		found, problems := w.scanner.Scan(ctx, w.declared, w.cfg.EngineIDs)
		if ctx.Err() != nil {
			return
		}
		if !maps.Equal(known, w.cfg.EngineIDs) {
			if err := config.SaveConfig(w.cfg); err != nil {
				w.logger.Printf("warning: the engines' ids could not be saved: %v", err)
			}
		}
		frame := framing.Engines{Engines: make([]framing.EngineInfo, len(found))}
		for i, e := range found {
			frame.Engines[i] = framing.EngineInfo{
				ID: e.ID, Kind: string(e.Kind), Version: e.Version,
				Parallel: e.Parallel, ModelsDigest: e.ModelsDigest,
			}
		}
		if key := fmt.Sprint(frame.Engines, problems); key != sent {
			w.forwarder.SetEngines(found)
			if err := conn.Send(ctx, frame); err != nil {
				return
			}
			sent = key
			w.report(found, problems)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(rescanInterval):
		}
	}
}

func (w *engineWatcher) report(found []engines.Engine, problems []string) {
	if len(found) == 0 {
		w.logger.Printf("no engine answers yet — looking again every %s", rescanInterval)
	}
	for _, e := range found {
		w.logger.Printf("  serving %s", describe(e))
	}
	for _, p := range problems {
		w.logger.Printf("  warning: %s", p)
	}
}

// === backoff =================================================================

type backoff struct {
	current time.Duration
	max     time.Duration
}

func newBackoff() *backoff {
	return &backoff{current: 1 * time.Second, max: 30 * time.Second}
}

func (b *backoff) next() time.Duration {
	d := b.current
	b.current *= 2
	if b.current > b.max {
		b.current = b.max
	}
	return d
}

func (b *backoff) reset() {
	b.current = 1 * time.Second
}

// === permanent errors ========================================================

type permanentError struct{ inner error }

func (e permanentError) Error() string { return "permanent: " + e.inner.Error() }
func (e permanentError) Unwrap() error { return e.inner }

func isPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}
