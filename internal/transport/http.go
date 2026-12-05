package transport

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/node"
	"webcode/internal/security"
)

const InstanceHeader = "X-RN-Instance-ID"
const NodeHeader = "X-RN-Node-ID"
const RequestHeader = "X-RN-Request-ID"

type traceKey struct{}

func RequestID(ctx context.Context) string { s, _ := ctx.Value(traceKey{}).(string); return s }

type HTTPOptions struct {
	NodeID, InstanceID string
	Gateway            bool
	OAuth              *security.ResourceServer
	DirectLink         *security.DirectLink
	NodeCredential     *security.NodeCredential
	// Exact canonical host (including port) when configured. Empty retains SDK
	// localhost protection. Forwarded headers never override authentication.
	AllowedHost string
	MutualTLS   bool
}

func HTTPHandler(backend Backend, o HTTPOptions) http.Handler {
	server := Server(backend)
	mcpHTTP := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 20 << 20, PropagateRequestCancellation: true, DisableLocalhostProtection: o.AllowedHost != ""})
	var endpoint http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o.InstanceID != "" {
			w.Header().Set(InstanceHeader, o.InstanceID)
			w.Header().Set(NodeHeader, o.NodeID)
			if expect := r.Header.Get(InstanceHeader); expect != "" && expect != o.InstanceID {
				http.Error(w, "node_instance_mismatch", http.StatusConflict)
				return
			}
			if expect := r.Header.Get(NodeHeader); expect != "" && expect != o.NodeID {
				http.Error(w, "node_identity_mismatch", http.StatusConflict)
				return
			}
		}
		mcpHTTP.ServeHTTP(w, r)
	})
	directEndpoint := o.DirectLink.Protect(endpoint)
	var oauthEndpoint http.Handler
	if o.OAuth != nil {
		oauthEndpoint = o.OAuth.Protect(endpoint)
	}
	if o.NodeCredential != nil {
		endpoint = o.NodeCredential.Protect(endpoint, oauthEndpoint, o.NodeID, o.InstanceID)
	} else if oauthEndpoint != nil {
		endpoint = oauthEndpoint
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", http.NewCrossOriginProtection().Handler(endpoint))
	if o.OAuth != nil {
		mux.Handle("/.well-known/oauth-protected-resource/mcp", o.OAuth.Metadata())
		mux.Handle("/.well-known/oauth-protected-resource", o.OAuth.Metadata())
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		mode := "loopback-development"
		if o.MutualTLS {
			mode = "mutual-tls"
		}
		if o.OAuth != nil {
			mode = "oauth"
			if o.MutualTLS {
				mode = "oauth+mutual-tls"
			}
		}
		if o.NodeCredential != nil {
			if mode == "loopback-development" {
				mode = "node-credential"
			} else {
				mode += "+node-credential"
			}
		}
		w.Header().Set("Content-Type", "application/json")
		// Deliberately no workspace paths, logs, credentials or job state here.
		_ = json.NewEncoder(w).Encode(node.Result{"status": "ok", "node_id": o.NodeID, "instance_id": o.InstanceID, "gateway": o.Gateway, "version": node.Version, "tools": len(ToolNames), "scope": mode})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o.AllowedHost != "" && !strings.EqualFold(r.Host, o.AllowedHost) {
			http.Error(w, "unexpected Host", 403)
			return
		}
		id := r.Header.Get(RequestHeader)
		if !validTraceID(id) {
			var b [16]byte
			_, _ = rand.Read(b[:])
			id = hex.EncodeToString(b[:])
		}
		r = r.Clone(context.WithValue(r.Context(), traceKey{}, id))
		r.Header = r.Header.Clone()
		r.Header.Set(RequestHeader, id)
		w.Header().Set(RequestHeader, id)
		start := time.Now()
		// Log only fixed public routes. Unknown paths may contain credentials.
		publicRoute := r.URL.Path == "/mcp" || r.URL.Path == "/healthz" || r.URL.Path == "/.well-known/oauth-protected-resource" || r.URL.Path == "/.well-known/oauth-protected-resource/mcp"
		logPath := "/[redacted]"
		if publicRoute {
			logPath = r.URL.Path
		}
		slog.Info("http.received", "request_id", id, "method", r.Method, "path", logPath, "node_id", o.NodeID)
		status := &statusWriter{ResponseWriter: w}
		if publicRoute {
			mux.ServeHTTP(status, r)
		} else {
			// Do not pass secret-bearing paths through ServeMux normalization:
			// redirect Location headers could otherwise repeat the credential.
			directEndpoint.ServeHTTP(status, r)
		}
		slog.Info("http.response_written", "request_id", id, "status", status.code, "duration_ms", time.Since(start).Milliseconds())
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *statusWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.WriteHeader(200)
	}
	return w.ResponseWriter.Write(p)
}
func (w *statusWriter) Flush() {
	if w.code == 0 {
		w.WriteHeader(200)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
func validTraceID(s string) bool {
	if len(s) != 32 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
