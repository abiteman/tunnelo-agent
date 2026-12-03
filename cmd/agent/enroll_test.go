package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/abiteman/tunnelo-agent/internal/config"
	"github.com/abiteman/tunnelo-agent/internal/register"
)

// A setup-token registration repeats one enrollment secret on every retry,
// so the gateway can tell a retry after a lost response from a second
// machine using the same token.
func TestRegisterRepeatsEnrollmentSecretOnRetry(t *testing.T) {
	var mu sync.Mutex
	var secrets, keys []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req register.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding request: %v", err)
		}
		mu.Lock()
		secrets = append(secrets, req.EnrollmentSecret)
		keys = append(keys, req.PublicKey)
		n := len(secrets)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Stands in for a response the agent never received.
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"not_ready","message":"retry"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"agent_id":"agt_1","agent_secret":"as_1","subdomain":"falcon","service_port":8096,`+
			`"wireguard":{"address":"10.77.0.42/32","peer":{"public_key":"GW=","endpoint":"wg.test:51820","allowed_ips":["10.77.0.1/32"]}}}`)
	}))
	defer ts.Close()

	cfg := &config.Config{Token: "ut_1", GatewayURL: ts.URL, StateDir: t.TempDir(), TunnelMode: register.TunnelManaged}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := registerAgent(context.Background(), cfg, nil, log); err != nil {
		t.Fatalf("registerAgent: %v", err)
	}
	if len(secrets) != 2 {
		t.Fatalf("gateway saw %d registrations, want 2", len(secrets))
	}
	if len(secrets[0]) < 32 || secrets[0] != secrets[1] {
		t.Fatalf("enrollment secrets %q then %q: want one secret of 32+ characters, repeated", secrets[0], secrets[1])
	}
	if keys[0] != keys[1] {
		t.Fatal("retry sent a different public key")
	}
}
