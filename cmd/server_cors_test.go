package cmd

import "testing"

func TestInitializeDynamicCORSUsesStartupConfiguration(t *testing.T) {
	original := DynamicCorsEnabled.Load()
	t.Cleanup(func() { DynamicCorsEnabled.Store(original) })
	initializeDynamicCORS(true)
	if !DynamicCorsEnabled.Load() {
		t.Fatal("startup CORS state was not enabled")
	}
	initializeDynamicCORS(false)
	if DynamicCorsEnabled.Load() {
		t.Fatal("startup CORS state was not disabled")
	}
}
