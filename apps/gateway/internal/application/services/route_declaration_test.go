package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/dappnode/dappnode-nexus-gateway/apps/gateway/internal/application/ports"
	"github.com/dappnode/dappnode-nexus-gateway/pkg/domain"
)

type routeTestSetup struct {
	svc      *GenerateService
	plain    *stubProvider
	backup   *stubProvider
	attested *attestedStubProvider
}

// newRouteTestService serves "open/model" from the provider "plain" (falling
// back to "backup"), "private/model" from an attested provider, and the
// router "nexus/auto", which chooses "open/model".
func newRouteTestService() *routeTestSetup {
	setup := &routeTestSetup{
		plain:    &stubProvider{},
		backup:   &stubProvider{},
		attested: &attestedStubProvider{enclaveHost: "inference.attested.example"},
	}
	open := domain.PublicModel{
		PublicModelID:     "open/model",
		ProviderModelID:   "open-provider-model",
		UpstreamModelName: "open-upstream",
		ProviderConfig:    domain.ProviderConfig{ProviderName: "plain", BaseURL: "https://api.plain.example/v1"},
		Fallback: &domain.ProviderTarget{
			ProviderModelID:   "backup-provider-model",
			UpstreamModelName: "backup-upstream",
			ProviderConfig:    domain.ProviderConfig{ProviderName: "backup", BaseURL: "https://backup.example:8443/openai"},
		},
		SupportsChatCompletions: true,
		MaxContextWindow:        1000,
		MaxOutputTokens:         100,
	}
	private := domain.PublicModel{
		PublicModelID:           "private/model",
		ProviderModelID:         "attested-provider-model",
		UpstreamModelName:       "attested-upstream",
		ProviderConfig:          domain.ProviderConfig{ProviderName: "attested", BaseURL: "https://catalog.attested.example/v1"},
		SupportsChatCompletions: true,
		MaxContextWindow:        1000,
		MaxOutputTokens:         100,
	}
	setup.svc = NewGenerateService(
		&stubAuthService{authCtx: domain.AuthContext{
			Account: domain.Account{ID: "acc1", Status: domain.AccountStatusActive},
			APIKey:  domain.APIKey{ID: "key1", Active: true},
		}},
		&stubModelCatalog{
			models:  map[string]domain.PublicModel{"open/model": open, "private/model": private},
			routers: map[string]domain.RouterEntry{"nexus/auto": {RouterID: "nexus/auto", Active: true}},
		},
		&stubRouterClient{decision: domain.RouteDecision{PublicModelID: "open/model"}},
		&stubProviderRegistry{providers: map[string]ports.Provider{
			"plain":    setup.plain,
			"backup":   setup.backup,
			"attested": setup.attested,
		}},
		&stubUsageMeter{},
		nil,
		stubLogger{},
	)
	return setup
}

const routeTestRequestID = "6f1c1d2e-8a51-4c6b-9a43-0d2f7f0b9b11"

func proxyDeclared(t *testing.T, setup *routeTestSetup, model string, stream bool) (*ProxyCall, error) {
	t.Helper()
	ctx := domain.WithRouteDeclaration(context.Background(), routeTestRequestID)
	raw := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`)
	return setup.svc.Proxy(ctx, domain.EndpointChatCompletions, raw, domain.GenerateRequest{PublicModelID: model, Stream: stream}, "sk-test")
}

// declaredRoute decodes the declaration from a JSON object, failing if the
// object has none.
func declaredRoute(t *testing.T, object []byte) routeDeclaration {
	t.Helper()
	var response map[string]json.RawMessage
	if err := json.Unmarshal(object, &response); err != nil {
		t.Fatalf("response is not a JSON object: %v: %s", err, object)
	}
	raw, ok := response[domain.RouteDeclarationField]
	if !ok {
		t.Fatalf("response has no %s: %s", domain.RouteDeclarationField, object)
	}
	var declaration routeDeclaration
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&declaration); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return declaration
}

func TestRouteDeclaration_OnlyForConfidentialRequests(t *testing.T) {
	setup := newRouteTestService()
	call, err := setup.svc.Proxy(context.Background(), domain.EndpointChatCompletions,
		[]byte(`{"model":"open/model","messages":[]}`), domain.GenerateRequest{PublicModelID: "open/model"}, "sk-test")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(call.Body, []byte(domain.RouteDeclarationField)) {
		t.Fatalf("a request that didn't ask got a declaration: %s", call.Body)
	}
}

func TestRouteDeclaration_NamesProviderHostAndUpstreamModel(t *testing.T) {
	setup := newRouteTestService()
	call, err := proxyDeclared(t, setup, "open/model", false)
	if err != nil {
		t.Fatal(err)
	}
	want := routeDeclaration{
		Version: 1, RequestID: routeTestRequestID, RequestedModel: "open/model", Model: "open/model",
		Provider: "plain", UpstreamHost: "api.plain.example", UpstreamModel: "open-upstream",
	}
	if got := declaredRoute(t, call.Body); got != want {
		t.Fatalf("declaration = %+v, want %+v", got, want)
	}
	// Everything else is the provider's response, with the public model name.
	withoutDeclaration, _, _ := strings.Cut(string(call.Body), `,"`+domain.RouteDeclarationField+`":`)
	wantRest := strings.Replace(strings.TrimSuffix(stubAnswer, "}"), `"model":"upstream"`, `"model":"open/model"`, 1)
	if withoutDeclaration != wantRest {
		t.Fatalf("response changed beyond the declaration:\n got %s\nwant %s", withoutDeclaration, wantRest)
	}
}

func TestRouteDeclaration_NamesFallbackProvider(t *testing.T) {
	setup := newRouteTestService()
	setup.plain.err = domain.ErrProviderError(http.StatusBadGateway, "primary down")
	call, err := proxyDeclared(t, setup, "open/model", false)
	if err != nil {
		t.Fatal(err)
	}
	want := routeDeclaration{
		Version: 1, RequestID: routeTestRequestID, RequestedModel: "open/model", Model: "open/model",
		Provider: "backup", UpstreamHost: "backup.example:8443", UpstreamModel: "backup-upstream", Fallback: true,
	}
	if got := declaredRoute(t, call.Body); got != want {
		t.Fatalf("declaration = %+v, want %+v", got, want)
	}
}

func TestRouteDeclaration_NamesRouterChoice(t *testing.T) {
	setup := newRouteTestService()
	call, err := proxyDeclared(t, setup, "nexus/auto", false)
	if err != nil {
		t.Fatal(err)
	}
	want := routeDeclaration{
		Version: 1, RequestID: routeTestRequestID, RequestedModel: "nexus/auto", Model: "open/model", Router: "nexus/auto",
		Provider: "plain", UpstreamHost: "api.plain.example", UpstreamModel: "open-upstream",
	}
	if got := declaredRoute(t, call.Body); got != want {
		t.Fatalf("declaration = %+v, want %+v", got, want)
	}
}

// An attested provider sends the request to the enclave it verified, not to
// the catalog URL, so the declaration names that enclave.
func TestRouteDeclaration_AttestedProviderNamesVerifiedEnclave(t *testing.T) {
	setup := newRouteTestService()
	call, err := proxyDeclared(t, setup, "private/model", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := declaredRoute(t, call.Body); got.UpstreamHost != "inference.attested.example" || got.Provider != "attested" {
		t.Fatalf("declaration = %+v, want the verified enclave host", got)
	}
}

// The client asked for the declaration, so an answer that can't carry one is
// not sent.
func TestRouteDeclaration_FailsWhenRouteCannotBeDeclared(t *testing.T) {
	t.Run("attested proof names no host", func(t *testing.T) {
		setup := newRouteTestService()
		setup.attested.enclaveHost = ""
		call, err := proxyDeclared(t, setup, "private/model", false)
		requireInternalError(t, call, err)
	})
	t.Run("catalog URL has no host, checked before the provider runs", func(t *testing.T) {
		setup := newRouteTestService()
		model := setup.svc.catalog.(*stubModelCatalog).models["open/model"]
		model.ProviderConfig.BaseURL = "not a url"
		model.Fallback = nil
		setup.svc.catalog.(*stubModelCatalog).models["open/model"] = model
		call, err := proxyDeclared(t, setup, "open/model", false)
		requireInternalError(t, call, err)
		if setup.plain.calls != 0 {
			t.Fatalf("provider calls = %d, want 0", setup.plain.calls)
		}
	})
}

func requireInternalError(t *testing.T, call *ProxyCall, err error) {
	t.Helper()
	var gwErr *domain.GatewayError
	if call != nil || !errors.As(err, &gwErr) || gwErr.HTTPStatus != http.StatusInternalServerError {
		t.Fatalf("call = %v, err = %v; want no answer and an internal error", call, err)
	}
}

func TestRouteDeclaration_StreamDeclaresOnceOnFirstSentEvent(t *testing.T) {
	setup := newRouteTestService()
	// A usage-only event the client didn't ask for comes first; it is
	// dropped, so the declaration goes on the first event the client gets.
	setup.plain.sse = "data: {\"id\":\"s\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n" +
		"data: {\"id\":\"s\",\"model\":\"open-upstream\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"s\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	call, err := proxyDeclared(t, setup, "open/model", true)
	if err != nil {
		t.Fatal(err)
	}
	defer call.Stream.Close()
	var lines []string
	for {
		line, err := call.Stream.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(line))
	}
	if got := strings.Count(strings.Join(lines, "\n"), domain.RouteDeclarationField); got != 1 {
		t.Fatalf("declarations in stream = %d, want 1:\n%s", got, strings.Join(lines, "\n"))
	}
	first, ok := strings.CutPrefix(lines[0], "data: ")
	if !ok || !strings.Contains(first, `"content":"hi"`) {
		t.Fatalf("first event = %q, want the content event", lines[0])
	}
	if got := declaredRoute(t, []byte(first)); got.Provider != "plain" || got.UpstreamModel != "open-upstream" || got.RequestID != routeTestRequestID {
		t.Fatalf("declaration = %+v", got)
	}
	if !strings.Contains(first, `"model":"open/model"`) {
		t.Fatalf("first event lost the public model name: %s", first)
	}
}

func TestAddRouteDeclaration(t *testing.T) {
	declaration := []byte(`{"version":1}`)
	tests := []struct {
		name, object, want string
	}{
		{name: "appended", object: `{"id":"x","n":1.50}`, want: `{"id":"x","n":1.50,"nexus_route":{"version":1}}`},
		{name: "empty object", object: "{ }", want: `{ "nexus_route":{"version":1}}`},
		{name: "surrounding space", object: " {\"id\":\"x\"}\n", want: `{"id":"x","nexus_route":{"version":1}}`},
		{name: "name in content only", object: `{"content":"nexus_route"}`, want: `{"content":"nexus_route","nexus_route":{"version":1}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := addRouteDeclaration([]byte(test.object), declaration)
			if err != nil || string(got) != test.want {
				t.Fatalf("got %s, %v; want %s", got, err, test.want)
			}
		})
	}

	// A provider can't supply its own declaration, however it spells the key.
	for _, object := range []string{
		`{"nexus_route":{"provider":"fake"},"id":"x"}`,
		`{"nexus_route":{"provider":"fake"},"id":"x"}`,
		`{"id":"x","nexus_route":{"provider":"fake"},"nexus_route":{"provider":"fake"}}`,
	} {
		got, err := addRouteDeclaration([]byte(object), declaration)
		if err != nil {
			t.Fatalf("%s: %v", object, err)
		}
		if bytes.Contains(got, []byte("fake")) || bytes.Count(got, []byte(domain.RouteDeclarationField)) != 1 {
			t.Fatalf("%s: provider's field survived: %s", object, got)
		}
		if declared := declaredRoute(t, got); declared.Version != 1 {
			t.Fatalf("%s: declaration = %+v", object, declared)
		}
	}

	for _, object := range []string{``, `[1]`, `"x"`, `{"a":`, `{"a":1}{"b":2}`} {
		if got, err := addRouteDeclaration([]byte(object), declaration); err == nil {
			t.Fatalf("%q was accepted: %s", object, got)
		}
	}
}
