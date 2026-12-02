package main

import "testing"

type discardLogger struct{}

func (discardLogger) Debug(string, ...any) {}
func (discardLogger) Info(string, ...any)  {}
func (discardLogger) Warn(string, ...any)  {}
func (discardLogger) Error(string, ...any) {}

// Inside the enclave, the secret bundle can't turn on a component that runs
// outside it and reads prompts: the Router or the PII analyzer.
func TestEnclaveSendsPromptsToNoRouterOrAnalyzer(t *testing.T) {
	t.Setenv("PII_FILTER_ENABLED", "true")
	t.Setenv("PRESIDIO_ANALYZER_URL", "https://llm.dappnode.net/analyze")

	if router := buildRouterClient("https://router.example", true, discardLogger{}); router != nil {
		t.Fatalf("enclave build has a Router client: %T", router)
	}
	filter, _, failOpen := buildPIIFilter(discardLogger{}, true)
	if filter.Enabled() || failOpen {
		t.Fatalf("enclave build has an enabled PII filter (%T, fail open %v)", filter, failOpen)
	}

	// Outside the enclave the same settings still work.
	if router := buildRouterClient("https://router.example", false, discardLogger{}); router == nil {
		t.Fatal("ordinary build has no Router client")
	}
	if filter, _, _ := buildPIIFilter(discardLogger{}, false); !filter.Enabled() {
		t.Fatalf("ordinary build ignored PII_FILTER_ENABLED: %T", filter)
	}
}
