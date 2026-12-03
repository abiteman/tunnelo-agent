// Command agent is the Tunnelo client: it registers this host with the
// gateway, keeps a WireGuard tunnel up, and reports health so the user's
// subdomain always reflects reality.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/abiteman/tunnelo-agent/internal/config"
	"github.com/abiteman/tunnelo-agent/internal/detect"
	"github.com/abiteman/tunnelo-agent/internal/heartbeat"
	"github.com/abiteman/tunnelo-agent/internal/register"
	"github.com/abiteman/tunnelo-agent/internal/speedtest"
	"github.com/abiteman/tunnelo-agent/internal/tunnel"
)

// version is injected by goreleaser at build time.
var version = "dev"

func main() {
	cfg, err := config.Load(os.Args[1:])
	if err != nil {
		fatalConfigError(err, 2)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, log); err != nil && !errors.Is(err, context.Canceled) {
		// Every path run() can fail on (bad/expired token, a registration the
		// gateway rejected as unfixable-by-retry) is the same "config problem,
		// not a network blip" class as a bad flag/env var — retryable errors
		// are handled with backoff inside run() and never reach here. So this
		// gets the identical banner treatment as a config.Load failure below.
		log.Error("agent exiting", "error", err)
		fatalConfigError(err, 1)
	}
	log.Info("agent stopped")
}

// fatalConfigError prints a deliberately loud, actionable banner for an
// unrecoverable configuration problem (a bad flag/env var, an expired or
// invalid token, a registration the gateway rejected outright) and exits.
//
// docker logs is the ONLY place these are visible — the agent hasn't reached
// the gateway or the dashboard yet, so there is no other channel to surface
// this on. Restarting can't fix a config error, so with --restart
// unless-stopped the container will keep cycling until the user edits their
// docker command and reruns it; a bare one-line error (the previous
// behavior) reads exactly like a transient crash, not "go fix your command,"
// especially once it's buried under repeated restart spam.
func fatalConfigError(err error, code int) {
	fmt.Fprintln(os.Stderr, "tunnelo-agent: configuration error —", err)
	fmt.Fprintln(os.Stderr, "tunnelo-agent: this will NOT fix itself by restarting — fix the environment/flags above, then: docker rm -f tunnelo && <rerun your corrected install command>")
	fmt.Fprintln(os.Stderr, "tunnelo-agent: (with --restart unless-stopped this container will keep restarting until it's fixed — that's expected, not a crash)")
	os.Exit(code)
}

// runService is one resolved service at runtime: the local spec joined with
// the gateway's subdomain/name assignment, plus its prober.
type runService struct {
	spec   config.ServiceSpec
	name   string
	sub    string
	prober *detect.Prober
}

func run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	log.Info("tunnelo agent starting", "version", version, "gateway", cfg.GatewayURL, "services", len(cfg.Services))

	state, err := register.LoadState(cfg.StateDir)
	if err != nil {
		return err
	}
	switch {
	case state == nil:
		if state, err = registerAgent(ctx, cfg, nil, log); err != nil {
			return err
		}
	case !samePorts(state.Ports(), specPorts(cfg.Services)):
		// The configured service set changed: re-register with this agent's own
		// credentials (reusing the existing key so the tunnel doesn't reset) to
		// pick up added/removed services. No token needed: tokens only enroll.
		log.Info("service set changed since last run; re-registering",
			"was", state.Ports(), "now", specPorts(cfg.Services))
		next, rerr := registerAgent(ctx, cfg, state, log)
		switch {
		case errors.Is(rerr, errKeepExisting):
			log.Warn("this gateway can't apply service changes without a token yet; keeping the existing services — set TUNNELO_TOKEN to apply the change",
				"registered", state.Ports(), "configured", specPorts(cfg.Services))
		case errors.Is(rerr, errServiceCap):
			log.Warn("keeping the existing services: "+rerr.Error(),
				"registered", state.Ports(), "configured", specPorts(cfg.Services))
		case rerr != nil:
			return rerr
		default:
			state = next
		}
	default:
		log.Info("using existing registration", "agent_id", state.AgentID,
			"subdomain", state.Subdomain, "services", len(state.Services))
	}

	syncSpecs(cfg, state, log)
	services, err := buildServices(cfg, state)
	if err != nil {
		return err
	}

	group, ctx := errgroup.WithContext(ctx)

	// In external mode the user's own WireGuard carries the tunnel; the
	// agent only renders the peer config and keeps reporting health.
	var tunnelSource heartbeat.TunnelStatusSource
	if cfg.TunnelMode == register.TunnelExternal {
		if err := writeWgQuickConfig(cfg, state, log); err != nil {
			return err
		}
	} else {
		tunnelIP, manager, err := buildTunnel(cfg, state, log)
		if err != nil {
			return err
		}
		tunnelSource = manager
		group.Go(func() error { return manager.Run(ctx) })

		// One forwarder per service: the tunnel-side listen port equals the
		// service's local port, and each dials its own local target.
		for _, sv := range services {
			port := strconv.Itoa(sv.spec.Port)
			forwarder := &tunnel.Forwarder{
				// net.JoinHostPort brackets IPv6 hosts (e.g. [::1]:8096) so
				// net.Dial/Listen accept them.
				ListenAddr: net.JoinHostPort(tunnelIP, port),
				TargetAddr: net.JoinHostPort(sv.spec.Host, port),
				Logger:     log.With("service", sv.name, "subdomain", sv.sub),
			}
			group.Go(func() error { return forwarder.Run(ctx) })
		}
	}

	// Dashboard-requested speed test re-runs arrive via heartbeat
	// responses; single-flight so a duplicate request can't stack tests.
	var speedtestRunning atomic.Bool
	hbServices := make([]heartbeat.Service, 0, len(services))
	for _, sv := range services {
		hbServices = append(hbServices, heartbeat.Service{Name: sv.name, Prober: sv.prober})
	}
	sender := &heartbeat.Sender{
		GatewayURL:   cfg.GatewayURL,
		AgentID:      state.AgentID,
		AgentSecret:  state.AgentSecret,
		AgentVersion: version,
		Interval:     time.Duration(state.HeartbeatInterval) * time.Second,
		Tunnel:       tunnelSource,
		Services:     hbServices,
		OnSpeedtestRequest: func() {
			if !speedtestRunning.CompareAndSwap(false, true) {
				return
			}
			log.Info("speed test re-run requested from dashboard")
			go func() {
				defer speedtestRunning.Store(false)
				runSpeedtest(ctx, cfg, state, log)
			}()
		},
		Logger: log,
	}
	group.Go(func() error {
		err := sender.Run(ctx)
		if errors.Is(err, heartbeat.ErrAgentRevoked) {
			// Key regenerated from the dashboard: this registration is dead.
			log.Error("gateway revoked this agent; removing local state — regenerate the token in the Tunnelo dashboard and restart with it to set up again")
			if rmErr := register.Remove(cfg.StateDir); rmErr != nil {
				log.Error("removing state", "error", rmErr)
			}
		}
		return err
	})

	if cfg.Speedtest || !state.SpeedtestDone {
		group.Go(func() error {
			runSpeedtest(ctx, cfg, state, log)
			return nil
		})
	}

	log.Info("agent running", "subdomain", state.Subdomain, "services", len(services))
	return group.Wait()
}

// buildServices joins the gateway's per-service assignments (state) with the
// local specs by port, building each service's prober. The configuration
// wins; a registered port that isn't configured any more (a service change
// the gateway refused, so the old registration stays) runs from the spec
// saved with the registration. See registeredSpec.
func buildServices(cfg *config.Config, state *register.State) ([]runService, error) {
	byPort := make(map[int]config.ServiceSpec, len(cfg.Services))
	for _, sp := range cfg.Services {
		byPort[sp.Port] = sp
	}
	out := make([]runService, 0, len(state.Services))
	for _, ss := range state.Services {
		sp, ok := byPort[ss.Port]
		if !ok {
			sp = registeredSpec(cfg, ss)
		}
		out = append(out, runService{
			spec:   sp,
			name:   ss.Name,
			sub:    ss.Subdomain,
			prober: detect.New(sp.URL, sp.HealthPath, sp.Type),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no services resolved from the registration")
	}
	return out, nil
}

// registeredSpec is the local spec a registered service was set up with:
// the one saved in state, or, for state written by older agents (no saved
// spec), the same port on the first configured service's host.
func registeredSpec(cfg *config.Config, ss register.ServiceState) config.ServiceSpec {
	if ss.Host != "" && ss.URL != "" {
		return config.ServiceSpec{Host: ss.Host, Port: ss.Port, URL: ss.URL, HealthPath: ss.HealthPath, Type: ss.Type}
	}
	host, healthPath := "127.0.0.1", ""
	if len(cfg.Services) > 0 {
		host, healthPath = cfg.Services[0].Host, cfg.Services[0].HealthPath
	}
	return config.ServiceSpec{
		Host:       host,
		Port:       ss.Port,
		URL:        "http://" + net.JoinHostPort(host, strconv.Itoa(ss.Port)),
		HealthPath: healthPath,
	}
}

// rememberSpecs saves each registered service's local spec in state.
func rememberSpecs(state *register.State, specs []config.ServiceSpec) {
	byPort := make(map[int]config.ServiceSpec, len(specs))
	for _, sp := range specs {
		byPort[sp.Port] = sp
	}
	for i, ss := range state.Services {
		if sp, ok := byPort[ss.Port]; ok {
			state.Services[i].Host = sp.Host
			state.Services[i].URL = sp.URL
			state.Services[i].HealthPath = sp.HealthPath
			state.Services[i].Type = sp.Type
		}
	}
}

// syncSpecs records the current local spec of every configured, registered
// port and saves the state when that changed. A service can move host
// without a re-registration, and a later refused change should fall back to
// where each service last ran, not where it was first registered.
func syncSpecs(cfg *config.Config, state *register.State, log *slog.Logger) {
	before := slices.Clone(state.Services)
	rememberSpecs(state, cfg.Services)
	if slices.Equal(before, state.Services) {
		return
	}
	if err := state.Save(cfg.StateDir); err != nil {
		log.Warn("saving service specs", "error", err)
	}
}

// errKeepExisting means a re-registration couldn't run (an older gateway
// without agent re-registration, and no token to fall back on); the caller
// keeps the current registration.
var errKeepExisting = errors.New("re-registration unavailable; keeping existing registration")

// errServiceCap means the gateway refused a service change because the
// account would exceed its service limit; the existing registration stays.
var errServiceCap = errors.New("gateway refused the service change: too many services")

// registerAgent obtains a tunnel configuration, retrying transient gateway
// errors with backoff. With no prev it enrolls with the user token. With prev
// it re-registers with prev's own agent credentials and reuses its WireGuard
// key (a re-registration for a changed service set must not reset the
// tunnel); against a gateway too old for that it falls back to the token if
// one is set.
func registerAgent(ctx context.Context, cfg *config.Config, prev *register.State, log *slog.Logger) (*register.State, error) {
	enrolled := prev != nil && prev.AgentID != "" && prev.AgentSecret != ""
	if !enrolled && cfg.Token == "" {
		return nil, errors.New("not registered yet: set TUNNELO_TOKEN (or --token) to the token from your Tunnelo dashboard")
	}

	key, err := registrationKey(prev)
	if err != nil {
		return nil, err
	}

	reports := make([]register.ServiceReport, 0, len(cfg.Services))
	for _, sp := range cfg.Services {
		res := detectOne(ctx, sp, log)
		reports = append(reports, register.ServiceReport{
			Port: sp.Port, Type: res.Type, Detected: res.Reachable, Version: res.Version,
		})
	}
	req := register.Request{
		PublicKey:    key.PublicKey().String(),
		AgentVersion: version,
		TunnelMode:   cfg.TunnelMode,
		Services:     reports,
	}
	if req.Hostname, err = os.Hostname(); err != nil {
		req.Hostname = "unknown"
	}

	client := register.NewClient(cfg.GatewayURL)
	var resp *register.Response
	if enrolled {
		resp, err = withRetry(ctx, log, func() (*register.Response, error) {
			return client.Reregister(ctx, prev.AgentID, prev.AgentSecret, req)
		})
		var apiErr *register.APIError
		switch {
		case errors.As(err, &apiErr) && apiErr.NotFound():
			if cfg.Token == "" {
				return nil, errKeepExisting
			}
			log.Info("gateway has no agent re-registration; re-registering with the token")
			enrolled = false
		case errors.As(err, &apiErr) && apiErr.Code == "too_many_services":
			return nil, fmt.Errorf("%w: %s", errServiceCap, apiErr.Message)
		case errors.As(err, &apiErr) && apiErr.Code == "invalid_agent":
			// This enrollment is gone (token regenerated, account removed): drop
			// the dead state so a fresh token enrolls cleanly, and use the
			// configured token now if there is one.
			log.Warn("gateway revoked this agent's enrollment; removing local state")
			if rmErr := register.Remove(cfg.StateDir); rmErr != nil {
				log.Error("removing state", "error", rmErr)
			}
			if cfg.Token == "" {
				return nil, errors.New("this agent's enrollment was revoked: regenerate the token in the Tunnelo dashboard and restart with TUNNELO_TOKEN set to it")
			}
			enrolled = false
		}
	}
	if !enrolled {
		// The token is spent by the first registration that reaches the
		// gateway. The enrollment secret, repeated on every retry below, lets
		// a retry after a lost response still get this enrollment's
		// credentials.
		enrollReq := req
		if enrollReq.EnrollmentSecret, err = newEnrollmentSecret(); err != nil {
			return nil, err
		}
		resp, err = withRetry(ctx, log, func() (*register.Response, error) {
			return client.Register(ctx, cfg.Token, enrollReq)
		})
	}
	if err != nil {
		return nil, err
	}

	state := &register.State{
		AgentID:           resp.AgentID,
		AgentSecret:       resp.AgentSecret,
		Subdomain:         resp.Subdomain,
		PrivateKey:        key.String(),
		WireGuard:         resp.WireGuard,
		ServicePort:       resp.ServicePort,
		Services:          serviceStates(resp),
		HeartbeatInterval: resp.HeartbeatInterval,
		Speedtest:         resp.Speedtest,
	}
	rememberSpecs(state, cfg.Services)
	if err := state.Save(cfg.StateDir); err != nil {
		return nil, err
	}
	log.Info("registered with gateway", "agent_id", state.AgentID,
		"subdomain", state.Subdomain, "services", len(state.Services))
	return state, nil
}

// registrationKey reuses prev's key (no tunnel reset on re-register) or
// generates a fresh one.
func registrationKey(prev *register.State) (wgtypes.Key, error) {
	if prev != nil && prev.PrivateKey != "" {
		key, err := wgtypes.ParseKey(prev.PrivateKey)
		if err != nil {
			return wgtypes.Key{}, fmt.Errorf("parsing existing WireGuard key: %w", err)
		}
		return key, nil
	}
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		return wgtypes.Key{}, fmt.Errorf("generating WireGuard keypair: %w", err)
	}
	return key, nil
}

// newEnrollmentSecret returns a random enrollment secret (see
// register.Request.EnrollmentSecret).
func newEnrollmentSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating enrollment secret: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// withRetry runs a registration call, retrying transient errors.
func withRetry(ctx context.Context, log *slog.Logger, call func() (*register.Response, error)) (*register.Response, error) {
	backoff := 2 * time.Second
	for {
		resp, err := call()
		if err == nil {
			return resp, nil
		}
		var apiErr *register.APIError
		if errors.As(err, &apiErr) {
			if apiErr.Code == "token_used" {
				return nil, fmt.Errorf("this setup token was already used by another machine — regenerate it in the Tunnelo dashboard and use the new one: %w", err)
			}
			if apiErr.Fatal() {
				return nil, fmt.Errorf("registration rejected — check your token in the Tunnelo dashboard: %w", err)
			}
			if apiErr.NotFound() {
				return nil, err
			}
			if !apiErr.Retryable() {
				return nil, fmt.Errorf("gateway rejected the registration request (agent/gateway version mismatch?): %w", err)
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Warn("registration failed, retrying", "error", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

// serviceStates maps the registration response's service assignments to
// persisted state, synthesizing a single primary from the top-level fields if
// the gateway returned no services array.
func serviceStates(resp *register.Response) []register.ServiceState {
	if len(resp.Services) == 0 {
		return []register.ServiceState{{Name: resp.Subdomain, Subdomain: resp.Subdomain, Port: resp.ServicePort}}
	}
	out := make([]register.ServiceState, 0, len(resp.Services))
	for _, s := range resp.Services {
		out = append(out, register.ServiceState{Name: s.Name, Subdomain: s.Subdomain, Port: s.ServicePort})
	}
	return out
}

// detectOne probes one service for the registration request.
func detectOne(ctx context.Context, sp config.ServiceSpec, log *slog.Logger) detect.Result {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res := detect.New(sp.URL, sp.HealthPath, sp.Type).Probe(probeCtx)
	if res.Reachable {
		log.Info("service detected", "url", sp.URL, "type", res.Type, "version", res.Version)
	} else {
		log.Warn("service not detected (will keep checking via heartbeat)", "url", sp.URL, "error", res.Err)
	}
	return res
}

// samePorts reports whether two port sets are equal regardless of order.
func samePorts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[int]int, len(a))
	for _, p := range a {
		seen[p]++
	}
	for _, p := range b {
		seen[p]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

// specPorts returns the local ports of the configured services.
func specPorts(specs []config.ServiceSpec) []int {
	ports := make([]int, 0, len(specs))
	for _, sp := range specs {
		ports = append(ports, sp.Port)
	}
	return ports
}

func buildTunnel(cfg *config.Config, state *register.State, log *slog.Logger) (string, *tunnel.Manager, error) {
	// MTU: explicit override > registration value > conservative fallback.
	// 1280 (IPv6 minimum) survives the CGNAT/464XLAT/PPPoE paths common on
	// residential links, where WireGuard's usual 1420 silently black-holes
	// full-size packets: handshakes pass, TCP data stalls.
	mtu := cfg.MTU
	if mtu == 0 {
		mtu = state.WireGuard.MTU
	}
	if mtu == 0 {
		mtu = 1280
	}
	tcfg := tunnel.Config{
		InterfaceName:  cfg.Interface,
		PrivateKey:     state.PrivateKey,
		Address:        state.WireGuard.Address,
		MTU:            mtu,
		ForceUserspace: cfg.Userspace,
		Peer: tunnel.PeerConfig{
			PublicKey:           state.WireGuard.Peer.PublicKey,
			Endpoint:            state.WireGuard.Peer.Endpoint,
			AllowedIPs:          state.WireGuard.Peer.AllowedIPs,
			PersistentKeepalive: time.Duration(state.WireGuard.Peer.PersistentKeepalive) * time.Second,
		},
	}
	ip, err := tcfg.TunnelIP()
	if err != nil {
		return "", nil, err
	}
	return ip, tunnel.NewManager(tcfg, log), nil
}

// writeWgQuickConfig renders the peer config for the user's own WireGuard.
// An existing file is left untouched (the user may have merged or edited
// it); delete it to regenerate.
func writeWgQuickConfig(cfg *config.Config, state *register.State, log *slog.Logger) error {
	path := cfg.WgConfigOut
	if path == "" {
		path = filepath.Join(cfg.StateDir, "tunnelo-wg.conf")
	}
	if _, err := os.Stat(path); err == nil {
		log.Info("external tunnel mode: wg-quick config already written", "path", path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating config dir: %w", err)
	}
	if err := os.WriteFile(path, []byte(state.WgQuickConfig()), 0o600); err != nil {
		return fmt.Errorf("writing wg-quick config: %w", err)
	}
	log.Info("external tunnel mode: wrote wg-quick config — add it to your WireGuard setup",
		"path", path,
		"note", fmt.Sprintf("the gateway routes %s to your tunnel IP on port %d", state.Subdomain, servicePort(state)))
	return nil
}

func servicePort(state *register.State) int {
	if state.ServicePort > 0 {
		return state.ServicePort
	}
	return 8096
}

// runSpeedtest is best-effort: a failed test never takes the agent down.
func runSpeedtest(ctx context.Context, cfg *config.Config, state *register.State, log *slog.Logger) {
	runner := &speedtest.Runner{
		GatewayURL:  cfg.GatewayURL,
		AgentID:     state.AgentID,
		AgentSecret: state.AgentSecret,
		Config:      state.Speedtest,
	}
	result, err := runner.Run(ctx)
	if result != nil {
		log.Info("upload speed test complete — this is your ISP's ceiling for remote streaming",
			"upload_mbps", fmt.Sprintf("%.1f", result.UploadMbps),
			"bytes_sent", result.BytesSent)
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("speed test", "error", err)
		}
		return
	}
	state.SpeedtestDone = true
	if err := state.Save(cfg.StateDir); err != nil {
		log.Warn("saving state after speed test", "error", err)
	}
}
