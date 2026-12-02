package domain

import "context"

// RouteDeclarationField is the top-level response field in which a
// confidential response declares where the Gateway sent its request.
const RouteDeclarationField = "nexus_route"

// RouteDeclarationVersion is the version of the declaration's shape.
const RouteDeclarationVersion = 1

type routeDeclarationKey struct{}

// WithRouteDeclaration marks a request whose response must declare the
// route it took: the model that answered, the provider, the host the Gateway
// sent the request to and the upstream model name. requestID is the client's
// own request ID, which the declaration repeats.
//
// Only the confidential endpoint sets it, after decrypting the request. Its
// response is encrypted to keys only the client and the enclave hold, so the
// declaration is written by the attested code and nothing outside the enclave
// can change it. Which provider and model serve a public model is catalog
// data from outside the enclave; the declaration makes the choice visible on
// every response.
func WithRouteDeclaration(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, routeDeclarationKey{}, requestID)
}

// RouteDeclarationRequestID returns the client request ID set by
// WithRouteDeclaration, and whether ctx asks for a declaration.
func RouteDeclarationRequestID(ctx context.Context) (string, bool) {
	requestID, ok := ctx.Value(routeDeclarationKey{}).(string)
	return requestID, ok
}
