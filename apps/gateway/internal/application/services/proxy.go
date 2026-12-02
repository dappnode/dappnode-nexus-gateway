package services

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/dappnode/dappnode-nexus-gateway/apps/gateway/internal/adapters/http/middleware"
	"github.com/dappnode/dappnode-nexus-gateway/apps/gateway/internal/adapters/observability/metrics"
	"github.com/dappnode/dappnode-nexus-gateway/apps/gateway/internal/application/ports"
	"github.com/dappnode/dappnode-nexus-gateway/pkg/domain"
	"github.com/dappnode/dappnode-nexus-gateway/pkg/observability/logfields"
	"github.com/google/uuid"
)

// maxSSELine bounds one SSE line (a whole tool call can arrive in one).
const maxSSELine = 16 << 20

// ProxyCall is a proxied request: the provider's response goes to the client
// as it came, except the model field (the public model) and, for keys that
// mask PII, the restored text.
type ProxyCall struct {
	Model domain.PublicModel
	// Stream is set for streaming requests.
	Stream *ProxyStream
	// Body is the response of a non-streaming request.
	Body []byte
}

// Proxy runs an inference request. The gateway authenticates, routes,
// validates, masks PII for keys that ask for it, reserves credit, and meters
// the usage it reads from the response; it never rebuilds the request or the
// response.
func (s *GenerateService) Proxy(ctx context.Context, endpoint string, raw []byte, req domain.GenerateRequest, bearerToken string) (*ProxyCall, error) {
	start := time.Now()
	requestID := middleware.GetRequestID(ctx)

	authCtx, err := s.auth.AuthenticateAPIKey(ctx, bearerToken)
	if err != nil {
		err = clientGone(ctx, err)
		s.recordTerminalOutcome(metrics.OutcomeError, endpoint, req, nil, time.Since(start).Milliseconds())
		s.recordError(endpoint, req, nil, metrics.PhaseRequest, err)
		return nil, err
	}
	// reject names the account and model on an error that ends the request
	// before any provider call, for the handler's log line.
	reject := func(err error, model *domain.PublicModel) error {
		if model == nil {
			return domain.Annotate(err, "account_id", authCtx.Account.ID, "requested_model", req.PublicModelID)
		}
		return domain.Annotate(err, "account_id", authCtx.Account.ID, "model", model.PublicModelID, "provider", model.ProviderConfig.ProviderName)
	}
	if authCtx.Account.IsGuest {
		err := s.checkGuestModel(ctx, endpoint, req.PublicModelID)
		if err == nil {
			limit := authCtx.Account.GuestMaxOutputTokens
			if limit <= 0 {
				limit = s.guestMaxOutputTokens
			}
			raw, req, err = capOutput(raw, req, limit)
		}
		if err != nil {
			err = clientGone(ctx, err)
			s.recordTerminalOutcome(metrics.OutcomeError, endpoint, req, nil, time.Since(start).Milliseconds())
			s.recordError(endpoint, req, nil, metrics.PhaseRequest, err)
			return nil, reject(err, nil)
		}
	}
	// Only the confidential chat endpoint can set this; see
	// domain.WithAttestedInference.
	attested := domain.AttestedInferenceRequired(ctx)
	if attested && endpoint != domain.EndpointChatCompletions {
		err := domain.ErrAttestedInferenceUnavailable(req.PublicModelID)
		s.recordTerminalOutcome(metrics.OutcomeError, endpoint, req, nil, time.Since(start).Milliseconds())
		s.recordError(endpoint, req, nil, metrics.PhaseRequest, err)
		return nil, reject(err, nil)
	}
	var model domain.PublicModel
	execReq := req
	if endpoint == domain.EndpointSystemOne {
		model, err = s.catalog.GetPublicModel(ctx, req.PublicModelID)
	} else {
		model, execReq, err = s.resolveModel(ctx, req)
	}
	if err != nil {
		err = clientGone(ctx, err)
		s.recordTerminalOutcome(metrics.OutcomeError, endpoint, req, nil, time.Since(start).Milliseconds())
		s.recordError(endpoint, req, nil, metrics.PhaseRequest, err)
		return nil, reject(err, nil)
	}
	if err := s.validateRequest(endpoint, execReq, model); err != nil {
		s.recordTerminalOutcome(metrics.OutcomeError, endpoint, execReq, &model, time.Since(start).Milliseconds())
		s.recordError(endpoint, execReq, &model, metrics.PhaseRequest, err)
		s.recordFailure(ctx, nil, &authCtx, endpoint, &execReq, &model, err, nil, time.Since(start).Milliseconds())
		return nil, reject(err, &model)
	}
	// Refused before any credit is held; attempt checks every target again.
	if attested && !s.attestedTarget(model.ProviderConfig.ProviderName) {
		err := domain.ErrAttestedInferenceUnavailable(execReq.PublicModelID).WithMeta("provider", model.ProviderConfig.ProviderName)
		s.recordTerminalOutcome(metrics.OutcomeError, endpoint, execReq, &model, time.Since(start).Milliseconds())
		s.recordError(endpoint, execReq, &model, metrics.PhaseRequest, err)
		s.recordFailure(ctx, nil, &authCtx, endpoint, &execReq, &model, err, nil, time.Since(start).Milliseconds())
		return nil, reject(err, &model)
	}
	// Masking sends the prompt to the PII analyzer, which is not attested code,
	// so attested inference skips it: only attested code reads that prompt.
	masked, mapping := raw, (*domain.PIIMapping)(nil)
	if !attested {
		var err error
		masked, mapping, err = s.maskBody(ctx, raw, authCtx.APIKey.PIIMode, endpoint)
		if err != nil {
			err = clientGone(ctx, err)
			s.recordTerminalOutcome(metrics.OutcomeError, endpoint, execReq, &model, time.Since(start).Milliseconds())
			s.recordError(endpoint, execReq, &model, metrics.PhaseRequest, err)
			s.recordFailure(ctx, nil, &authCtx, endpoint, &execReq, &model, err, nil, time.Since(start).Milliseconds())
			return nil, reject(err, &model)
		}
	}
	// The hold covers the prompt as sent upstream, after masking.
	if tokens, ok := estimateInputTokens(endpoint, masked); ok {
		execReq.EstimatedInputTokens = &tokens
	}
	reservationID, err := s.metering.Reserve(ctx, authCtx, endpoint, execReq, model, uuid.NewString())
	if err != nil {
		err = clientGone(ctx, err)
		s.recordTerminalOutcome(metrics.OutcomeError, endpoint, execReq, &model, time.Since(start).Milliseconds())
		s.recordError(endpoint, execReq, &model, metrics.PhaseRequest, err)
		return nil, reject(err, &model)
	}
	// From here the provider runs and bills us, so the request no longer
	// follows the client's connection. A client that hangs up still gets its
	// answer finished, and is charged the usage the provider reports at the
	// end. Cutting the answer off instead would leave no usage to charge,
	// while the provider still bills what it generated. clientCtx only stops
	// a fallback answer nobody would read.
	clientCtx := ctx
	ctx = context.WithoutCancel(ctx)
	ctx, cancelInference := context.WithCancelCause(ctx)
	stopRenewal := func() {}
	if keeper, ok := s.metering.(ports.ReservationKeeper); ok {
		stopRenewal = keeper.KeepReservation(ctx, reservationID, func() {
			cancelInference(domain.ErrInternal("credit reservation could not be maintained").WithMeta("dependency", "metering", "cause", domain.CauseCreditHoldLost))
		})
	}
	stopLease := func() { stopRenewal(); cancelInference(nil) }
	finish := func(target domain.PublicModel, o outcome) {
		defer stopLease()
		if cause, ok := context.Cause(ctx).(*domain.GatewayError); ok && o.err != nil {
			o.err = cause
		}
		o.err = sanitizeErrorWithPIIMapping(o.err, mapping)
		s.finishProxy(ctx, authCtx, endpoint, execReq, target, requestID, reservationID, start, o)
	}
	unmask := func(target domain.PublicModel) *unmasker {
		return newUnmasker(mapping, s.logger, "request_id", requestID, "endpoint", endpoint, "model", execReq.PublicModelID,
			"provider", target.ProviderConfig.ProviderName, "pii_mode", authCtx.APIKey.PIIMode)
	}

	// A confidential request gets, inside its encrypted response, where the
	// enclave sent it; see domain.WithRouteDeclaration.
	declarer := newRouteDeclarer(ctx, req, execReq)

	attempt := func(target domain.PublicModel, fallback bool) (*ProxyCall, error) {
		if err := s.validateRequest(endpoint, execReq, target); err != nil {
			return nil, err
		}
		provider, err := s.registry.GetProvider(target.ProviderConfig.ProviderName)
		if err != nil {
			// A provider name the catalog uses but this build doesn't know is
			// Nexus's configuration, not the provider's outage.
			return nil, domain.ErrProviderUnavailable(target.ProviderConfig.ProviderName).WithMeta(
				"fault", domain.FaultNexus, "cause", domain.CauseProviderNotRegistered)
		}
		verified := attestedTransport(provider)
		if attested && !verified {
			return nil, domain.ErrAttestedInferenceUnavailable(execReq.PublicModelID).WithMeta(
				"provider", target.ProviderConfig.ProviderName)
		}
		if err := declarer.check(target, verified); err != nil {
			return nil, errRouteDeclaration(target, err)
		}
		upstreamStart := time.Now()
		if !execReq.Stream {
			body, proof, err := provider.Complete(ctx, masked, target)
			recordUpstreamLatency(execReq.PublicModelID, target.ProviderConfig.ProviderName, upstreamStart, err)
			if err != nil {
				return nil, err
			}
			if attested && proof == nil {
				return nil, errMissingTransportProof(target)
			}
			var rewritten []byte
			var o outcome
			if endpoint == domain.EndpointSystemOne {
				rewritten, o, err = observeSystemOne(body, target.PublicModelID, unmask(target))
			} else {
				rewritten, o, err = observeJSON(body, target.PublicModelID, unmask(target))
			}
			if err != nil {
				return nil, err
			}
			declaration, err := declarer.declare(target, verified, proof, fallback)
			if err == nil && declaration != nil {
				rewritten, err = addRouteDeclaration(rewritten, declaration)
			}
			if err != nil {
				return nil, errRouteDeclaration(target, err)
			}
			o.proof = proof
			finish(target, o)
			return &ProxyCall{Model: target, Body: rewritten}, nil
		}
		resp, err := provider.Stream(ctx, masked, target)
		recordUpstreamLatency(execReq.PublicModelID, target.ProviderConfig.ProviderName, upstreamStart, err)
		if err != nil {
			return nil, err
		}
		if attested && resp.Proof == nil {
			resp.Body.Close()
			return nil, errMissingTransportProof(target)
		}
		declaration, err := declarer.declare(target, verified, resp.Proof, fallback)
		if err != nil {
			resp.Body.Close()
			return nil, errRouteDeclaration(target, err)
		}
		stream := newProxyStream(resp.Body, target.PublicModelID)
		stream.proof = resp.Proof
		stream.route = declaration
		stream.hideUsage = !wantsUsage(raw)
		stream.unmask = unmask(target)
		// Nothing has reached the client yet: an upstream that fails before its
		// first output can still fall back.
		if err := stream.prime(); err != nil {
			stream.body.Close()
			return nil, err
		}
		stream.onEnd = func(o outcome) { finish(target, o) }
		return &ProxyCall{Model: target, Stream: stream}, nil
	}

	call, err := attempt(model, false)
	executed := model
	if err != nil && clientCtx.Err() == nil && shouldTryFallback(ctx, err, model.Fallback) &&
		withProviderTarget(model, *model.Fallback).SupportsEndpoint(endpoint) &&
		(!attested || s.attestedTarget(model.Fallback.ProviderConfig.ProviderName)) {
		executed = withProviderTarget(model, *model.Fallback)
		s.logFallback(requestID, model, executed, sanitizeErrorWithPIIMapping(err, mapping))
		metrics.RecordFallback(endpoint, model.PublicModelID, model.ProviderConfig.ProviderName, executed.ProviderConfig.ProviderName, err)
		call, err = attempt(executed, true)
	}
	if err != nil {
		defer stopLease()
		if cause, ok := context.Cause(ctx).(*domain.GatewayError); ok {
			err = cause
		}
		err = sanitizeErrorWithPIIMapping(err, mapping)
		fields := s.buildErrorLogFields(ctx, requestID, &authCtx, endpoint, execReq.PublicModelID, executed, err, time.Since(start).Milliseconds())
		s.logger.Error("provider request failed", fields...)
		s.recordGeneration(metrics.OutcomeError, endpoint, execReq, executed, time.Since(start).Milliseconds())
		s.recordError(endpoint, execReq, &executed, metrics.PhaseProvider, err)
		s.recordFailure(ctx, &reservationID, &authCtx, endpoint, &execReq, &executed, err, nil, time.Since(start).Milliseconds())
		return nil, err
	}
	return call, nil
}

// attestedTransport reports whether a provider adapter verifies its upstream's
// attestation before sending anything; see ports.AttestedProvider.
func attestedTransport(provider ports.Provider) bool {
	attested, ok := provider.(ports.AttestedProvider)
	return ok && attested.AttestedTransport()
}

// attestedTarget reports whether the named provider is served by an adapter
// with an attested transport.
func (s *GenerateService) attestedTarget(providerName string) bool {
	provider, err := s.registry.GetProvider(providerName)
	return err == nil && attestedTransport(provider)
}

// errMissingTransportProof is an attested adapter that returned no proof of
// the transport it used. Attested inference fails closed on it, so the answer
// is discarded rather than delivered without evidence.
func errMissingTransportProof(target domain.PublicModel) *domain.GatewayError {
	return domain.ErrProviderUnavailable(target.ProviderConfig.ProviderName).WithMeta(
		"fault", domain.FaultNexus, "reason", "attested provider returned no transport proof")
}

// outcome is what the gateway read from a proxied response.
type outcome struct {
	providerID string
	finish     *string
	usage      *domain.Usage
	proof      *domain.TinfoilTransportProof
	err        error  // Set when the response failed.
	end        string // How a stream ended, for logs.
	// Stream diagnostics: data events read, and ones that were not JSON.
	chunks, malformed int
}

// finishProxy meters and logs a proxied response.
func (s *GenerateService) finishProxy(ctx context.Context, authCtx domain.AuthContext, endpoint string, req domain.GenerateRequest, model domain.PublicModel, requestID, reservationID string, start time.Time, o outcome) {
	ctx = context.WithoutCancel(ctx) // Accounting outlives the client.
	latencyMs := time.Since(start).Milliseconds()
	fields := []any{
		"request_id", requestID, "reservation_id", reservationID, "provider_request_id", o.providerID,
		"account_id", authCtx.Account.ID, "endpoint", endpoint, "model", req.PublicModelID,
		"provider", model.ProviderConfig.ProviderName, "provider_model", model.UpstreamModelName,
		"stream", req.Stream, "stream_end", o.end, "finish_reason", logfields.FinishReason(o.finish),
		"usage_received", o.usage != nil, "usage", o.usage, "latency_ms", latencyMs,
		"chunks_received", o.chunks, "malformed_chunks", o.malformed,
	}
	if o.err != nil {
		fields = append(fields, "error_type", fmt.Sprintf("%T", o.err))
		s.logger.Error("generation failed", append(fields, domain.DiagnosticFields(o.err)...)...)
		s.recordGeneration(metrics.OutcomeError, endpoint, req, model, latencyMs)
		phase := metrics.PhaseProvider
		if req.Stream {
			phase = metrics.PhaseStream
		}
		s.recordError(endpoint, req, &model, phase, o.err)
		s.recordFailure(ctx, &reservationID, &authCtx, endpoint, &req, &model, o.err, o.usage, latencyMs)
		return
	}
	result := domain.GenerateResult{
		ID: o.providerID, PublicModelID: model.PublicModelID, ProviderName: model.ProviderConfig.ProviderName,
		ProviderModelID: model.ProviderModelID, FinishReason: o.finish, Usage: o.usage, TinfoilProof: o.proof,
	}
	if result.TinfoilProof != nil && result.TinfoilProof.ProviderResponseID == "" {
		result.TinfoilProof.ProviderResponseID = o.providerID
	}
	s.storeTinfoilProof(ctx, authCtx, model, result)
	metrics.RecordUsage(o.usage, req.PublicModelID, model.ProviderConfig.ProviderName)
	if o.usage == nil {
		s.logger.Warn("generation completed without usage", fields...)
	}
	s.recordGeneration(metrics.OutcomeSuccess, endpoint, req, model, latencyMs)
	s.logger.Info("generation completed", append(fields, "gateway_status", 200, "upstream_status", 200)...)
	if err := s.metering.RecordSuccess(ctx, reservationID, authCtx, endpoint, req, result, model, latencyMs); err != nil {
		s.logger.Error("failed to record usage", "request_id", requestID, "reservation_id", reservationID, "error_type", fmt.Sprintf("%T", err))
	}
}

// chunk is what the gateway reads from a provider's JSON: never content.
type chunk struct {
	ID      string  `json:"id"`
	Model   *string `json:"model"`
	Choices []struct {
		Index *int `json:"index"`
		Delta *struct {
			Role             *string           `json:"role"`
			Content          *string           `json:"content"`
			ReasoningContent *string           `json:"reasoning_content"`
			Reasoning        *string           `json:"reasoning"`
			ToolCalls        []json.RawMessage `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage    *usageJSON      `json:"usage"`
	Error    json.RawMessage `json:"error"`
	BaseResp *struct {
		StatusCode int    `json:"status_code"`
		StatusMsg  string `json:"status_msg"`
	} `json:"base_resp"`
}

type usageJSON struct {
	PromptTokens         int64 `json:"prompt_tokens"`
	CompletionTokens     int64 `json:"completion_tokens"`
	TotalTokens          int64 `json:"total_tokens"`
	PromptCacheHitTokens int64 `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *usageJSON) domain() *domain.Usage {
	if u == nil {
		return nil
	}
	usage := &domain.Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, TotalTokens: u.TotalTokens, CacheReadTokens: u.PromptCacheHitTokens}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		usage.CacheReadTokens = u.PromptTokensDetails.CachedTokens
	}
	return usage
}

// failure reports an error a provider sent in a 200 body or mid-stream.
func (c *chunk) failure() error {
	if c.BaseResp != nil && c.BaseResp.StatusCode != 0 {
		return domain.ErrProviderError(http.StatusBadGateway, "provider returned an unsuccessful response").WithMeta("upstream_code", c.BaseResp.StatusCode)
	}
	if len(c.Error) > 0 && string(c.Error) != "null" {
		return domain.ErrProviderError(http.StatusBadGateway, "provider stream failed")
	}
	return nil
}

// commits reports whether a chunk carries output, after which the response
// belongs to the client and can no longer fall back.
func (c *chunk) commits() bool {
	for _, choice := range c.Choices {
		if choice.FinishReason != nil {
			return true
		}
		if d := choice.Delta; d != nil && (len(d.ToolCalls) > 0 ||
			(d.Content != nil && *d.Content != "") ||
			(d.ReasoningContent != nil && *d.ReasoningContent != "") ||
			(d.Reasoning != nil && *d.Reasoning != "")) {
			return true
		}
	}
	return false
}

func (c *chunk) finishReason() *string {
	for _, choice := range c.Choices {
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			return choice.FinishReason
		}
	}
	return nil
}

// rewriteModel names the public model in a JSON object. Only the value of
// the top-level "model" field changes; every other byte stays as sent.
func rewriteModel(raw []byte, c *chunk, public string) []byte {
	if c.Model == nil || *c.Model == public {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return raw
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return raw
		}
		afterKey := int(dec.InputOffset())
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return raw
		}
		if key != "model" {
			continue
		}
		end := int(dec.InputOffset())
		start := afterKey
		for start < end && (raw[start] == ':' || raw[start] == ' ' || raw[start] == '\t' || raw[start] == '\n' || raw[start] == '\r') {
			start++
		}
		name, _ := json.Marshal(public)
		return bytes.Join([][]byte{raw[:start], name, raw[end:]}, nil)
	}
	return raw
}

// observeJSON reads a non-streaming response.
func observeJSON(body []byte, public string, unmask *unmasker) ([]byte, outcome, error) {
	var c chunk
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, outcome{}, domain.ErrProviderError(http.StatusBadGateway, "provider returned an invalid response")
	}
	if err := c.failure(); err != nil {
		return nil, outcome{}, err
	}
	if unmask != nil {
		body = unmask.body(body)
		unmask.report(false)
	}
	return rewriteModel(body, &c, public), outcome{providerID: c.ID, finish: c.finishReason(), usage: c.Usage.domain(), end: "complete"}, nil
}

// ProxyStream relays a provider's SSE stream line by line, reading usage and
// the finish reason as they pass. Lines are forwarded exactly, except the
// model field of JSON events.
type ProxyStream struct {
	body    io.ReadCloser
	scanner *bufio.Scanner
	public  string
	pending [][]byte
	proof   *domain.TinfoilTransportProof
	onEnd   func(outcome)

	// hideUsage drops usage-only events the client didn't ask for (the
	// gateway requests them to meter); usage is still read from them.
	hideUsage bool
	skipBlank bool
	// unmask restores PII placeholders, for keys that mask.
	unmask *unmasker
	// route is the route declaration, added to the first event the client
	// gets; routeSent records that it was.
	route     []byte
	routeSent bool

	o       outcome
	sawDone bool
	// roleSent records choices whose role was sent: some providers repeat
	// it on every chunk, which clients that join fields (the OpenAI SDKs'
	// stream helpers) turn into "assistantassistant...".
	roleSent map[int]bool
	finished bool // Metered.
	chunks   int
}

// wantsUsage reports whether the client asked for usage in its stream.
func wantsUsage(raw []byte) bool {
	var req struct {
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	return json.Unmarshal(raw, &req) == nil && req.StreamOptions != nil && req.StreamOptions.IncludeUsage
}

// NewProxyStream relays body, naming the public model. The service creates
// streams; it is exported for handler tests.
func NewProxyStream(body io.ReadCloser, public string) *ProxyStream {
	return newProxyStream(body, public)
}

func newProxyStream(body io.ReadCloser, public string) *ProxyStream {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxSSELine)
	return &ProxyStream{body: body, scanner: scanner, public: public}
}

// prime reads until the first output, so an upstream that fails first can
// fall back without the client seeing anything.
func (p *ProxyStream) prime() error {
	for p.scanner.Scan() {
		lines, c := p.observe(p.scanner.Bytes())
		for _, line := range lines {
			if p.keep(line, c) {
				p.pending = append(p.pending, line)
			}
		}
		if p.o.err != nil {
			return p.o.err
		}
		if p.sawDone || (c != nil && c.commits()) {
			return nil
		}
	}
	if err := p.scanner.Err(); err != nil {
		return domain.ErrProviderError(http.StatusBadGateway, "provider stream failed before output")
	}
	if p.chunks == 0 {
		return domain.ErrProviderError(http.StatusBadGateway, "provider returned an empty stream")
	}
	return nil
}

// observe reads one line; data events are parsed for metering, get the
// public model name, and have PII restored for keys that mask. It returns
// the lines to send: usually the one it read.
func (p *ProxyStream) observe(raw []byte) ([][]byte, *chunk) {
	line := append([]byte(nil), raw...)
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return [][]byte{line}, nil
	}
	data = bytes.TrimPrefix(data, []byte(" "))
	if string(bytes.TrimSpace(data)) == "[DONE]" {
		p.sawDone = true
		if tail := p.heldTail(); tail != nil {
			return [][]byte{tail, {}, line}, nil
		}
		return [][]byte{line}, nil
	}
	var c chunk
	if json.Unmarshal(data, &c) != nil {
		p.o.malformed++
		return [][]byte{line}, nil
	}
	p.chunks++
	p.o.chunks = p.chunks
	if c.ID != "" {
		p.o.providerID = c.ID
	}
	if u := c.Usage.domain(); u != nil {
		p.o.usage = u
	}
	if f := c.finishReason(); f != nil {
		p.o.finish = f
	}
	if err := c.failure(); err != nil && p.o.err == nil {
		p.o.err = err
	}
	prefix := line[:len(line)-len(data)]
	data = p.dropRepeatedRole(data, &c)
	if p.unmask != nil && len(c.Choices) > 0 {
		data = p.unmask.event(data)
	}
	data = rewriteModel(data, &c, p.public)
	if p.route != nil && !p.routeSent && !p.hides(&c) {
		if declared, err := addRouteDeclaration(data, p.route); err == nil {
			data = declared
			p.routeSent = true
		}
	}
	return [][]byte{append(append([]byte(nil), prefix...), data...)}, &c
}

// dropRepeatedRole removes a role the stream already sent for a choice, as
// OpenAI sends it once. Events without a repeated role pass unchanged.
func (p *ProxyStream) dropRepeatedRole(data []byte, c *chunk) []byte {
	drop := map[string]bool{}
	for pos, choice := range c.Choices {
		if choice.Delta == nil || choice.Delta.Role == nil {
			continue
		}
		index := pos
		if choice.Index != nil {
			index = *choice.Index
		}
		if p.roleSent[index] {
			drop[strconv.Itoa(index)] = true
			continue
		}
		if p.roleSent == nil {
			p.roleSent = map[int]bool{}
		}
		p.roleSent[index] = true
	}
	if len(drop) == 0 {
		return data
	}
	obj, err := decodeObject(data)
	if err != nil {
		return data
	}
	choices, _ := obj["choices"].([]any)
	for pos, item := range choices {
		choice, _ := item.(map[string]any)
		if delta, ok := choice["delta"].(map[string]any); ok && drop[choiceIndex(choice["index"], pos)] {
			delete(delta, "role")
		}
	}
	out, err := marshalNoEscape(obj)
	if err != nil {
		return data
	}
	return out
}

// heldTail returns an event with PII-restored text still held back, if any.
func (p *ProxyStream) heldTail() []byte {
	if p.unmask == nil {
		return nil
	}
	if tail := p.unmask.tail(p.o.providerID, p.public); tail != nil {
		return append([]byte("data: "), tail...)
	}
	return nil
}

// keep reports whether a line goes to the client: everything does, except a
// usage-only event the client didn't ask for, with its blank separator.
func (p *ProxyStream) keep(line []byte, c *chunk) bool {
	if p.skipBlank && len(line) == 0 {
		p.skipBlank = false
		return false
	}
	p.skipBlank = false
	if c != nil && p.hides(c) {
		p.skipBlank = true
		return false
	}
	return true
}

// hides reports whether an event is a usage-only one the client didn't ask
// for.
func (p *ProxyStream) hides(c *chunk) bool {
	return p.hideUsage && len(c.Choices) == 0 && c.Usage != nil && len(c.Error) == 0
}

// Next returns the next line to send, without its newline. At the end it
// returns io.EOF (clean) or the read error.
func (p *ProxyStream) Next() ([]byte, error) {
	if len(p.pending) > 0 {
		line := p.pending[0]
		p.pending = p.pending[1:]
		return line, nil
	}
	for p.scanner.Scan() {
		lines, c := p.observe(p.scanner.Bytes())
		for _, line := range lines {
			if p.keep(line, c) {
				p.pending = append(p.pending, line)
			}
		}
		if len(p.pending) > 0 {
			return p.Next()
		}
	}
	if tail := p.heldTail(); tail != nil {
		p.pending = append(p.pending, tail, []byte{})
		return p.Next()
	}
	err := p.scanner.Err()
	switch {
	case p.o.err != nil:
		p.end("provider_error")
	case err == nil && (p.sawDone || p.o.finish != nil):
		p.end("complete")
	case err == nil:
		// The provider closed without a finish reason or [DONE]: the output
		// may be cut short; bill what it reported, and log it.
		p.end("eof_without_finish")
	case p.o.finish != nil:
		p.end("read_error_after_finish") // Complete; only trailing bytes were lost.
	default:
		p.o.err = domain.ErrProviderError(http.StatusBadGateway, "provider stream failed")
		p.end("read_error")
	}
	if err == nil {
		err = io.EOF
	}
	return nil, err
}

// Complete reports whether the provider finished the response cleanly.
func (p *ProxyStream) Complete() bool { return p.sawDone || p.o.finish != nil }

// SawDone reports whether the provider sent [DONE].
func (p *ProxyStream) SawDone() bool { return p.sawDone }

// Close releases the upstream. Closing before the end is a cancellation,
// unless the response had already finished.
func (p *ProxyStream) Close() error {
	if !p.finished {
		if p.o.finish == nil && p.o.err == nil {
			p.o.err = domain.ErrClientCanceled()
		}
		p.end("closed_before_eof")
	}
	return p.body.Close()
}

func (p *ProxyStream) end(how string) {
	if p.finished {
		return
	}
	p.finished = true
	p.o.end = how
	p.o.proof = p.proof
	if p.unmask != nil {
		p.unmask.report(true)
	}
	if p.onEnd != nil {
		p.onEnd(p.o)
	}
}
