package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abiteman/tunnelo-agent/internal/config"
	"github.com/abiteman/tunnelo-agent/internal/register"
)

func TestRegistrationFingerprintTracksOnlyGatewayVisibleChanges(t *testing.T) {
	base := &config.Config{
		TunnelMode: register.TunnelManaged,
		Services: []config.ServiceSpec{
			{Host: "192.168.1.10", Port: 8096, Type: "jellyfin"},
			{Host: "192.168.1.10", Port: 4533, Type: "navidrome"},
		},
	}
	original := registrationFingerprint(base)

	localIPChange := *base
	localIPChange.Services = append([]config.ServiceSpec(nil), base.Services...)
	localIPChange.Services[0].Host = "192.168.1.20"
	if got := registrationFingerprint(&localIPChange); got != original {
		t.Fatalf("local-only IP change altered gateway fingerprint: %q != %q", got, original)
	}

	portChange := *base
	portChange.Services = append([]config.ServiceSpec(nil), base.Services...)
	portChange.Services[1].Port = 4534
	if got := registrationFingerprint(&portChange); got == original {
		t.Fatal("service port change did not trigger gateway reconfiguration")
	}

	modeChange := *base
	modeChange.TunnelMode = register.TunnelExternal
	if got := registrationFingerprint(&modeChange); got == original {
		t.Fatal("tunnel mode change did not trigger gateway reconfiguration")
	}
}

func TestReconfigureInvalidAgentRemovesPersistedState(t *testing.T) {
	dir := t.TempDir()
	prev := &register.State{AgentID: "agt_revoked", AgentSecret: "as_revoked"}
	if err := prev.Save(dir); err != nil {
		t.Fatalf("save state: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"invalid_agent","message":"credentials revoked"}}`))
	}))
	t.Cleanup(server.Close)

	cfg := &config.Config{GatewayURL: server.URL, StateDir: dir}
	_, err := registerWithRetry(context.Background(), cfg, prev, register.Request{}, nil)
	if err == nil {
		t.Fatal("reconfigure returned nil error")
	}
	var apiErr *register.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "invalid_agent" {
		t.Fatalf("reconfigure error = %v, want invalid_agent", err)
	}
	state, loadErr := register.LoadState(dir)
	if loadErr != nil {
		t.Fatalf("load state: %v", loadErr)
	}
	if state != nil {
		t.Fatalf("state = %#v, want removed revoked credentials", state)
	}
}
