package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"

	"github.com/dappnode/dappnode-nexus-gateway/pkg/domain"
)

// routeDeclaration says where the Gateway sent a confidential request. It is
// added to the response as domain.RouteDeclarationField; see
// domain.WithRouteDeclaration.
type routeDeclaration struct {
	Version int `json:"version"`
	// RequestID is the client's request_id from the encrypted envelope.
	RequestID string `json:"request_id"`
	// RequestedModel is the model the client asked for: a public model or a
	// router such as nexus/auto.
	RequestedModel string `json:"requested_model"`
	// Model is the public model that answered. It differs from
	// RequestedModel when a router chose it.
	Model string `json:"model"`
	// Router is set when a router chose Model.
	Router string `json:"router,omitempty"`
	// Provider is the provider adapter that sent the request.
	Provider string `json:"provider"`
	// UpstreamHost is where the request went: the provider's host, or for a
	// provider verified by attestation, the enclave host it verified.
	UpstreamHost string `json:"upstream_host"`
	// UpstreamModel is the exact model name sent to the provider. The
	// response's own "model" field names the public model instead.
	UpstreamModel string `json:"upstream_model"`
	// Fallback is set when the primary provider failed and the request was
	// served by the model's fallback provider.
	Fallback bool `json:"fallback"`
}

// routeDeclarer writes the declarations of one request that asked for them
// (see domain.WithRouteDeclaration). A nil routeDeclarer declares nothing.
type routeDeclarer struct {
	requestID string
	// req is the request as the client sent it; execReq is after routing.
	req, execReq domain.GenerateRequest
}

func newRouteDeclarer(ctx context.Context, req, execReq domain.GenerateRequest) *routeDeclarer {
	requestID, ok := domain.RouteDeclarationRequestID(ctx)
	if !ok {
		return nil
	}
	return &routeDeclarer{requestID: requestID, req: req, execReq: execReq}
}

// check runs before a request goes to target, so a route that couldn't be
// declared fails before the provider runs. An attested provider's host comes
// from its proof, after the call.
func (d *routeDeclarer) check(target domain.PublicModel, attested bool) error {
	if d == nil || attested {
		return nil
	}
	_, err := upstreamHost(target, false, nil)
	return err
}

// declare returns the declaration for a request sent to target, as JSON.
// attested is whether the provider's adapter verifies its upstream by
// attestation; its proof then names the host.
func (d *routeDeclarer) declare(target domain.PublicModel, attested bool, proof *domain.TinfoilTransportProof, fallback bool) ([]byte, error) {
	if d == nil {
		return nil, nil
	}
	host, err := upstreamHost(target, attested, proof)
	if err != nil {
		return nil, err
	}
	declaration := routeDeclaration{
		Version:        domain.RouteDeclarationVersion,
		RequestID:      d.requestID,
		RequestedModel: d.req.PublicModelID,
		Model:          target.PublicModelID,
		Provider:       target.ProviderConfig.ProviderName,
		UpstreamHost:   host,
		UpstreamModel:  target.UpstreamModelName,
		Fallback:       fallback,
	}
	if d.execReq.RouterID != nil {
		declaration.Router = *d.execReq.RouterID
	}
	return marshalNoEscape(declaration)
}

// errRouteDeclaration fails a request whose route can't be declared. The
// client asked for the declaration, so the answer is not sent without it.
func errRouteDeclaration(target domain.PublicModel, err error) *domain.GatewayError {
	return domain.ErrInternal("an internal error occurred").WithMeta(
		"provider", target.ProviderConfig.ProviderName, "reason", "route declaration: "+err.Error())
}

// upstreamHost is the host the provider adapter sends the request to. An
// adapter that verifies its upstream by attestation (Tinfoil) sends it to the
// enclave it verified, which its proof names; the catalog URL only lists the
// provider's models. Every other adapter sends it to the catalog base URL.
func upstreamHost(target domain.PublicModel, attested bool, proof *domain.TinfoilTransportProof) (string, error) {
	if attested {
		if proof == nil || proof.EnclaveHost == nil || *proof.EnclaveHost == "" {
			return "", errors.New("attested provider proof names no enclave host")
		}
		return *proof.EnclaveHost, nil
	}
	parsed, err := url.Parse(target.ProviderConfig.BaseURL)
	if err != nil || parsed.Host == "" {
		return "", errors.New("provider base URL has no host")
	}
	return parsed.Host, nil
}

// addRouteDeclaration sets the declaration as a top-level field of a JSON
// object. A provider's own field of that name is replaced, so the client
// only ever reads the enclave's. Otherwise the field is inserted before the
// closing brace and every other byte stays as the provider sent it.
func addRouteDeclaration(object, declaration []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(object)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, errors.New("response is not a JSON object")
	}
	present, err := hasTopLevelKey(trimmed, domain.RouteDeclarationField)
	if err != nil {
		return nil, err
	}
	if present {
		obj, err := decodeObject(trimmed)
		if err != nil {
			return nil, err
		}
		obj[domain.RouteDeclarationField] = json.RawMessage(declaration)
		return marshalNoEscape(obj)
	}
	body := trimmed[:len(trimmed)-1]
	separator := ","
	if len(bytes.TrimSpace(body[1:])) == 0 {
		separator = ""
	}
	out := make([]byte, 0, len(trimmed)+len(declaration)+len(domain.RouteDeclarationField)+5)
	out = append(out, body...)
	out = append(out, separator+`"`+domain.RouteDeclarationField+`":`...)
	out = append(out, declaration...)
	return append(out, '}'), nil
}

// hasTopLevelKey reports whether a JSON object has key at its top level,
// comparing keys after unescaping, so "nexus\u005froute" counts too.
func hasTopLevelKey(object []byte, key string) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(object))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false, errors.New("response is not a JSON object")
	}
	found := false
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return false, errors.New("response is not a JSON object")
		}
		if name == key {
			found = true
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return false, errors.New("response is not a JSON object")
		}
	}
	if _, err := dec.Token(); err != nil {
		return false, errors.New("response is not a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return false, errors.New("response is not a single JSON object")
	}
	return found, nil
}
