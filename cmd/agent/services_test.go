package main

import (
	"io"
	"log/slog"
	"testing"

	"github.com/abiteman/tunnelo-agent/internal/config"
	"github.com/abiteman/tunnelo-agent/internal/register"
)

// After a refused service change the old registration stays, so its
// services keep running even when the new configuration dropped them.
func TestBuildServicesKeepsRegisteredServicesAfterRefusedChange(t *testing.T) {
	cfg := &config.Config{Services: []config.ServiceSpec{
		{Host: "192.168.1.5", Port: 8096, URL: "http://192.168.1.5:8096"},
		{Host: "192.168.1.5", Port: 9000, URL: "http://192.168.1.5:9000"},
	}}
	state := &register.State{Services: []register.ServiceState{
		{Name: "jellyfin", Subdomain: "falcon", Port: 8096},
		{Name: "radarr", Subdomain: "falcon-radarr", Port: 7878,
			Host: "10.0.0.9", URL: "http://10.0.0.9:7878", HealthPath: "/ping", Type: "radarr"},
	}}
	got, err := buildServices(cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("services = %d, want both registered services", len(got))
	}
	if got[1].spec.Host != "10.0.0.9" || got[1].spec.HealthPath != "/ping" || got[1].sub != "falcon-radarr" {
		t.Fatalf("radarr spec = %+v sub=%s, want the saved spec", got[1].spec, got[1].sub)
	}
}

// Disjoint ports used to leave nothing to run ("no services resolved").
func TestBuildServicesDisjointPortsStillRun(t *testing.T) {
	cfg := &config.Config{Services: []config.ServiceSpec{
		{Host: "192.168.1.5", Port: 4533, URL: "http://192.168.1.5:4533", HealthPath: "/health"},
	}}
	// State from an older agent: no saved spec.
	state := &register.State{Services: []register.ServiceState{
		{Name: "jellyfin", Subdomain: "falcon", Port: 8096},
	}}
	got, err := buildServices(cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].spec.Port != 8096 || got[0].spec.URL != "http://192.168.1.5:8096" {
		t.Fatalf("got %+v, want the registered port on the configured host", got)
	}
}

func TestRememberSpecsSavesLocalSpec(t *testing.T) {
	state := &register.State{Services: []register.ServiceState{{Port: 8096}, {Port: 1234}}}
	rememberSpecs(state, []config.ServiceSpec{
		{Host: "h", Port: 8096, URL: "http://h:8096", HealthPath: "/hp", Type: "jellyfin"},
	})
	if s := state.Services[0]; s.Host != "h" || s.URL != "http://h:8096" || s.HealthPath != "/hp" || s.Type != "jellyfin" {
		t.Fatalf("saved spec = %+v", s)
	}
	if state.Services[1].Host != "" {
		t.Fatal("unconfigured port got a spec")
	}
}

// A service that moved host without a re-registration has its saved spec
// updated, so a later refused change falls back to where it last ran.
func TestSyncSpecsFollowsMovedService(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{StateDir: dir, Services: []config.ServiceSpec{
		{Host: "10.0.0.20", Port: 8096, URL: "http://10.0.0.20:8096", HealthPath: "/health"},
	}}
	state := &register.State{AgentID: "ag_1", Services: []register.ServiceState{
		{Name: "jellyfin", Subdomain: "falcon", Port: 8096, Host: "10.0.0.9", URL: "http://10.0.0.9:8096"},
	}}
	syncSpecs(cfg, state, slog.New(slog.NewTextHandler(io.Discard, nil)))

	saved, err := register.LoadState(dir)
	if err != nil || saved == nil {
		t.Fatalf("state not saved: %v", err)
	}
	got := saved.Services[0]
	if got.Host != "10.0.0.20" || got.URL != "http://10.0.0.20:8096" || got.HealthPath != "/health" {
		t.Fatalf("saved spec = %+v, want the moved host", got)
	}

	// With the port now dropped from the config (a refused change), the
	// fallback runs it from the latest host.
	cfg.Services = []config.ServiceSpec{{Host: "10.0.0.20", Port: 9000, URL: "http://10.0.0.20:9000"}}
	svcs, err := buildServices(cfg, saved)
	if err != nil {
		t.Fatal(err)
	}
	if svcs[0].spec.URL != "http://10.0.0.20:8096" {
		t.Fatalf("fallback URL = %s, want the moved host", svcs[0].spec.URL)
	}
}
