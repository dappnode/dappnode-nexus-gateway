package handlers_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dappnode/dappnode-nexus-gateway/apps/gateway/internal/adapters/http/handlers"
	"github.com/dappnode/dappnode-nexus-gateway/apps/gateway/internal/adapters/providers/openai"
	"github.com/dappnode/dappnode-nexus-gateway/apps/gateway/internal/adapters/providers/registry"
	"github.com/dappnode/dappnode-nexus-gateway/apps/gateway/internal/application/services"
	"github.com/dappnode/dappnode-nexus-gateway/pkg/domain"
	"github.com/google/uuid"
	"github.com/tinfoilsh/encrypted-http-body-protocol/identity"
)

// End to end through the confidential endpoint, the chat handler, the
// service and the production OpenAI adapter against a local upstream: the
// decrypted response declares where the request went. Only auth, catalog and
// metering are faked.
func TestConfidentialResponseDeclaresRoute(t *testing.T) {
	t.Setenv("NEXUS_ROUTE_TEST_PROVIDER_API_KEY", "local-test-only")
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			var upstreamModel string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&request)
				upstreamModel = request.Model
				if !stream {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"chatcmpl-1","model":"local-upstream","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"model\":\"local-upstream\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"}}]}\n\n"+
					"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"+
					"data: {\"id\":\"chatcmpl-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n"+
					"data: [DONE]\n\n")
			}))
			defer upstream.Close()
			upstreamURL, err := url.Parse(upstream.URL)
			if err != nil {
				t.Fatal(err)
			}

			model := domain.PublicModel{
				PublicModelID: "vendor/model", ProviderModelID: "provider-model", UpstreamModelName: "local-upstream", Active: true,
				SupportsChatCompletions: true,
				ProviderConfig: domain.ProviderConfig{
					ProviderName: "novita", BaseURL: upstream.URL + "/openai",
					APIKeySecretRef: "NEXUS_ROUTE_TEST_PROVIDER_API_KEY",
				},
			}
			logger := &mockLogger{}
			providers := registry.NewRegistry()
			providers.Register("novita", openai.NewAdapter(5*time.Second))
			auth := &mockAuthService{authCtx: domain.AuthContext{
				Account: domain.Account{ID: "account-1", Status: domain.AccountStatusActive},
				APIKey:  domain.APIKey{ID: "key-1", Active: true},
			}}
			generate := services.NewGenerateService(auth, &mockModelCatalog{model: model}, nil, providers, &mockUsageMeter{}, nil, logger)
			chat := handlers.NewChatCompletionsHandler(services.NewChatCompletionsService(generate, logger), logger)
			serverIdentity, err := identity.NewIdentity()
			if err != nil {
				t.Fatal(err)
			}
			confidential, err := handlers.NewConfidentialChatCompletionsHandler(serverIdentity, auth, http.HandlerFunc(chat.Handle), logger)
			if err != nil {
				t.Fatal(err)
			}
			clientIdentity, err := identity.FromPublicKeyBytes(serverIdentity.MarshalPublicKey())
			if err != nil {
				t.Fatal(err)
			}

			requestID := uuid.NewString()
			envelope := fmt.Sprintf(`{"schema_version":1,"request_id":%q,"issued_at":%q,"request":{"model":"vendor/model","stream":%v,"messages":[{"role":"user","content":"hi"}]}}`,
				requestID, time.Now().UTC().Format(time.RFC3339), stream)
			request := httptest.NewRequest(http.MethodPost, "/v1/confidential/chat/completions", strings.NewReader(envelope))
			request.Header.Set("Authorization", "Bearer local-test-only")
			request.Header.Set("Content-Type", "application/json")
			requestContext, err := clientIdentity.EncryptRequestWithContext(request)
			if err != nil {
				t.Fatal(err)
			}
			recorder := httptest.NewRecorder()
			confidential.Handle(recorder, request)

			if bytes.Contains(recorder.Body.Bytes(), []byte(domain.RouteDeclarationField)) {
				t.Fatal("the declaration is visible outside the encrypted response")
			}
			response := recorder.Result()
			if err := requestContext.DecryptResponse(response); err != nil {
				t.Fatalf("decrypt response: %v (status %d)", err, recorder.Code)
			}
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusOK {
				t.Fatalf("status %d: %s", recorder.Code, body)
			}
			if upstreamModel != "local-upstream" {
				t.Fatalf("upstream got model %q", upstreamModel)
			}

			object := body
			if stream {
				if got := bytes.Count(body, []byte(domain.RouteDeclarationField)); got != 1 {
					t.Fatalf("declarations in stream = %d, want 1:\n%s", got, body)
				}
				line, _, _ := strings.Cut(string(body), "\n")
				first, ok := strings.CutPrefix(line, "data: ")
				if !ok {
					t.Fatalf("first line = %q", line)
				}
				object = []byte(first)
			}
			var decoded struct {
				Model string `json:"model"`
				Route struct {
					Version        int    `json:"version"`
					RequestID      string `json:"request_id"`
					RequestedModel string `json:"requested_model"`
					Model          string `json:"model"`
					Router         string `json:"router"`
					Provider       string `json:"provider"`
					UpstreamHost   string `json:"upstream_host"`
					UpstreamModel  string `json:"upstream_model"`
					Fallback       bool   `json:"fallback"`
				} `json:"nexus_route"`
			}
			if err := json.Unmarshal(object, &decoded); err != nil {
				t.Fatalf("decode %s: %v", object, err)
			}
			route := decoded.Route
			if decoded.Model != "vendor/model" || route.Version != 1 || route.RequestID != requestID ||
				route.RequestedModel != "vendor/model" || route.Model != "vendor/model" || route.Router != "" ||
				route.Provider != "novita" || route.UpstreamHost != upstreamURL.Host ||
				route.UpstreamModel != "local-upstream" || route.Fallback {
				t.Fatalf("response %s does not declare the route it took", object)
			}
		})
	}
}
