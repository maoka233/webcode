package gateway

import (
	"context"

	"webcode/internal/transport"
)

// MCP server and MCP client are separate protocol roles. In particular, an
// inbound SDK protocolVersion context value must not become the HTTP version
// of a downstream legacy initialize after a failed discover probe.
// Delegate lifetime methods, but do not forward inbound context values.
// Neither Background nor WithoutCancel is appropriate: both lose cancellation.
type outboundLifetime struct{ context.Context }

func (outboundLifetime) Value(any) any { return nil }

type outboundTraceKey struct{}

func outboundMCPContext(parent context.Context) context.Context {
	return context.WithValue(outboundLifetime{parent}, outboundTraceKey{}, gatewayRequestID(parent))
}

// The only application value crossing the role boundary is the Webcode trace.
// Keep the original transport lookup for direct callers and existing diagnostics.
func gatewayRequestID(ctx context.Context) string {
	if id, ok := ctx.Value(outboundTraceKey{}).(string); ok {
		return id
	}
	return transport.RequestID(ctx)
}
