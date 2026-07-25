package main

import (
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
