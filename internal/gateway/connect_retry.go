package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// connectMCPBeforeTools may reconnect once after a transient setup failure.
// It is used only for Connect, before even the identity tools/call is sent.
// Keep the caller's total deadline and successful session lifetime unchanged.
func connectMCPBeforeTools(ctx context.Context, nodeID string, connect func(context.Context) (*mcp.ClientSession, error)) (*mcp.ClientSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	session, err := connect(ctx)
	if err == nil {
		return session, nil
	}
	reason := connectRetryReason(ctx, err)
	if reason == "" {
		return session, err
	}
	slog.Warn("gateway.connect_retry", "request_id", gatewayRequestID(ctx), "node_id", nodeID,
		"attempt", 2, "reason", reason)
	return connect(ctx)
}

func connectRetryReason(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return ""
	}
	// Never infer transport failures from error text. Authentication, protocol,
	// certificate and response-decoding errors remain outside this retry.
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "network_timeout"
	}
	// Only the HTTP request's wrapped EOF is eligible. Bare EOF and truncated
	// response-body errors do not establish this pre-response failure phase.
	var requestError *url.Error
	if errors.As(err, &requestError) && requestError != nil && errors.Is(requestError.Err, io.EOF) {
		return "transport_eof"
	}
	return ""
}
