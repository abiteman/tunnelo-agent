package register

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReregisterUsesAgentCredentials(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		json.NewEncoder(w).Encode(validResponse())
	}))
	defer srv.Close()

	resp, err := NewClient(srv.URL).Reregister(context.Background(), "agt_1", "as_1", Request{PublicKey: "k="})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/agents/agt_1/reregister" || gotAuth != "Bearer as_1" {
		t.Errorf("request = %s with %q, want /v1/agents/agt_1/reregister with the agent secret", gotPath, gotAuth)
	}
	if resp.AgentID != "agt_test" {
		t.Errorf("agent_id = %q", resp.AgentID)
	}
}

// An older gateway has no re-register route: its mux answers a plain 404.
func TestReregisterOldGatewayNotFound(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	_, err := NewClient(srv.URL).Reregister(context.Background(), "agt_1", "as_1", Request{})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !apiErr.NotFound() {
		t.Fatalf("error = %v, want NotFound", err)
	}
}

func TestTokenUsedIsFatal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"error":{"code":"token_used","message":"already used"}}`))
	}))
	defer srv.Close()

	_, err := NewClient(srv.URL).Register(context.Background(), "ut", Request{})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !apiErr.Fatal() || apiErr.NotFound() {
		t.Fatalf("error = %v, want fatal token_used", err)
	}
}
