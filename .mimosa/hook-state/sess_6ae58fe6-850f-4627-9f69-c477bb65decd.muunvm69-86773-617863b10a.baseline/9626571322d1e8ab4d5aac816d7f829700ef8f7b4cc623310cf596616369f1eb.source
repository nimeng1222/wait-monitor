package qq

import "testing"

func TestInitRequiresHTTPSAggregationURL(t *testing.T) {
	if err := (&QQ{Addition: Addition{AggregationURL: "http://login.example"}}).Init(); err == nil {
		t.Fatal("expected plaintext aggregation URL to be rejected")
	}
	provider := &QQ{Addition: Addition{AggregationURL: "https://login.example"}}
	if err := provider.Init(); err != nil {
		t.Fatalf("HTTPS aggregation URL rejected: %v", err)
	}
	provider.Destroy()
}
