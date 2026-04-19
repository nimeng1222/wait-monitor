package oauth

import "testing"

func TestCurrentProviderFallsBackToDefault(t *testing.T) {
	All()
	currentProvider = nil

	provider := CurrentProvider()
	if provider == nil {
		t.Fatalf("expected default provider to be initialized")
	}
	if provider.GetName() != defaultProviderName {
		t.Fatalf("expected default provider %q, got %q", defaultProviderName, provider.GetName())
	}
	if provider.GetConfiguration() == nil {
		t.Fatalf("expected default provider configuration to be initialized")
	}
}
