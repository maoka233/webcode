package gateway

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/node"
	"webcode/internal/transport"
)

type connectRetryTestTimeout struct{ stage string }

func (e connectRetryTestTimeout) Error() string {
	return "fixture TLS handshake timeout: " + e.stage
}
func (connectRetryTestTimeout) Timeout() bool   { return true }
func (connectRetryTestTimeout) Temporary() bool { return true }

func connectRetryTestTransportErrors() []struct {
	name string
	err  error
} {
	return []struct {
		name string
		err  error
	}{
		{"network_timeout", &net.OpError{Op: "dial", Net: "tcp", Err: connectRetryTestTimeout{"fixture"}}},
		{"transport_eof", io.EOF},
	}
}

func TestConnectMCPBeforeToolsKeepsOriginalContext(t *testing.T) {
	for _, tc := range connectRetryTestTransportErrors() {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			deadline, _ := ctx.Deadline()
			want := new(mcp.ClientSession)
			first := fmt.Errorf("initialize: %w", &url.Error{
				Op: "Post", URL: "https://fixture.invalid/mcp", Err: tc.err,
			})
			calls := 0
			got, err := connectMCPBeforeTools(ctx, "fixture", func(actual context.Context) (*mcp.ClientSession, error) {
				calls++
				if actual != ctx {
					t.Fatal("connect received a replacement context")
				}
				if d, ok := actual.Deadline(); !ok || !d.Equal(deadline) {
					t.Fatal("connect deadline was refreshed")
				}
				if calls == 1 {
					return nil, first
				}
				return want, nil
			})
			if err != nil || got != want || calls != 2 {
				t.Fatalf("session=%p want=%p calls=%d error=%v", got, want, calls, err)
			}
			if ctx.Err() != nil {
				t.Fatal("successful connection context was cancelled")
			}

			calls = 0
			got, err = connectMCPBeforeTools(ctx, "fixture", func(actual context.Context) (*mcp.ClientSession, error) {
				calls++
				if actual != ctx {
					t.Fatal("successful first attempt received a replacement context")
				}
				return want, nil
			})
			if err != nil || got != want || calls != 1 || ctx.Err() != nil {
				t.Fatalf("successful first attempt was retried or cancelled: calls=%d error=%v", calls, err)
			}
		})
	}
}

func TestConnectMCPBeforeToolsStopsAfterOneRetry(t *testing.T) {
	for _, tc := range connectRetryTestTransportErrors() {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			first := fmt.Errorf("first initialize: %w", &url.Error{Op: "Post", URL: "https://fixture.invalid/mcp", Err: tc.err})
			last := fmt.Errorf("second initialize: %w", &url.Error{Op: "Post", URL: "https://fixture.invalid/mcp", Err: tc.err})
			calls := 0
			got, err := connectMCPBeforeTools(ctx, "fixture", func(actual context.Context) (*mcp.ClientSession, error) {
				calls++
				if actual != ctx {
					t.Fatal("retry replaced the original context")
				}
				if calls == 1 {
					return nil, first
				}
				if calls > 2 {
					t.Fatal("more than two connection attempts")
				}
				return nil, last
			})
			if got != nil || err != last || calls != 2 {
				t.Fatalf("session=%p calls=%d error=%v", got, calls, err)
			}
		})
	}
}

func TestConnectMCPBeforeToolsCancellationAndDeadline(t *testing.T) {
	t.Run("already_cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		_, err := connectMCPBeforeTools(ctx, "fixture", func(context.Context) (*mcp.ClientSession, error) {
			calls++
			return nil, &url.Error{Op: "Post", URL: "https://fixture.invalid/mcp", Err: io.EOF}
		})
		if err != context.Canceled || calls != 0 {
			t.Fatalf("calls=%d error=%v", calls, err)
		}
	})
	t.Run("already_expired", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		deadline, _ := ctx.Deadline()
		calls := 0
		_, err := connectMCPBeforeTools(ctx, "fixture", func(context.Context) (*mcp.ClientSession, error) {
			calls++
			return nil, &url.Error{Op: "Post", URL: "https://fixture.invalid/mcp", Err: io.EOF}
		})
		after, _ := ctx.Deadline()
		if err != context.DeadlineExceeded || calls != 0 || !after.Equal(deadline) {
			t.Fatalf("expired context was retried or extended: calls=%d error=%v", calls, err)
		}
	})
	for _, tc := range connectRetryTestTransportErrors() {
		t.Run("cancelled_during_first_attempt/"+tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			deadline, _ := ctx.Deadline()
			first := fmt.Errorf("initialize: %w", &url.Error{
				Op: "Post", URL: "https://fixture.invalid/mcp", Err: tc.err,
			})
			calls := 0
			_, err := connectMCPBeforeTools(ctx, "fixture", func(actual context.Context) (*mcp.ClientSession, error) {
				calls++
				if actual != ctx {
					t.Fatal("original context was replaced")
				}
				cancel()
				return nil, first
			})
			after, _ := ctx.Deadline()
			if err != first || calls != 1 || !after.Equal(deadline) {
				t.Fatalf("original connection error was replaced or retried: calls=%d error=%v", calls, err)
			}
		})
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		for _, withEOF := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/transport_eof_%t", cause, withEOF), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				deadline, _ := ctx.Deadline()
				first := fmt.Errorf("initialize aborted: %w", cause)
				if withEOF {
					// Cancellation wins even when the chain also matches a URL EOF.
					first = fmt.Errorf("initialize aborted: %w", &url.Error{
						Op: "Post", URL: "https://fixture.invalid/mcp", Err: errors.Join(cause, io.EOF),
					})
				}
				calls := 0
				_, err := connectMCPBeforeTools(ctx, "fixture", func(actual context.Context) (*mcp.ClientSession, error) {
					calls++
					if actual != ctx {
						t.Fatal("context was replaced")
					}
					return nil, first
				})
				after, _ := ctx.Deadline()
				if err != first || calls != 1 || !after.Equal(deadline) {
					t.Fatalf("cancellation/deadline error was retried: calls=%d error=%v", calls, err)
				}
			})
		}
	}
}

func TestConnectMCPBeforeToolsRejectsNonRetryableFailures(t *testing.T) {
	var invalid any
	jsonErr := json.Unmarshal([]byte("{"), &invalid)
	cases := []struct {
		name string
		err  error
	}{
		{"authentication", &node.Fault{Code: "node_authentication_failed", Message: "fixture rejection"}},
		{"identity", &node.Fault{Code: "node_instance_mismatch", Message: "fixture rejection"}},
		{"retryable_fault", &node.Fault{Code: "node_transport_error", Message: "timeout", Retryable: true}},
		{"protocol", errors.New("unsupported MCP protocol version")},
		{"json", jsonErr},
		{"bare_eof", io.EOF},
		{"wrapped_eof_without_url", fmt.Errorf("protocol decode: %w", io.EOF)},
		{"unexpected_eof", io.ErrUnexpectedEOF},
		{"wrapped_unexpected_eof", fmt.Errorf("initialize: %w", &url.Error{
			Op: "Post", URL: "https://fixture.invalid/mcp", Err: io.ErrUnexpectedEOF})},
		{"certificate", &url.Error{Op: "Post", URL: "https://fixture.invalid/mcp",
			Err: x509.UnknownAuthorityError{Cert: &x509.Certificate{DNSNames: []string{"fixture.invalid"}}}}},
		{"ordinary_timeout_text", errors.New("net/http: TLS handshake timeout")},
		{"non_timeout_network", &net.DNSError{Err: "no such host", Name: "fixture.invalid"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			calls := 0
			got, err := connectMCPBeforeTools(ctx, "fixture", func(context.Context) (*mcp.ClientSession, error) {
				calls++
				return nil, tc.err
			})
			if got != nil || err != tc.err || calls != 1 {
				t.Fatalf("non-timeout failure was changed or retried: calls=%d error=%v", calls, err)
			}
		})
	}
}

// These tools are isolated SDK mocks. The exec side effect is only an in-memory
// counter; no command, file mutation, external node or production service runs.
func connectRetryTestTools(t *testing.T, f *boundaryFixture, payload string) *atomic.Int32 {
	t.Helper()
	effects := new(atomic.Int32)
	server := mcp.NewServer(&mcp.Implementation{Name: "connect-retry-fixture", Version: "1"}, nil)
	for _, name := range []string{"context", "read", "exec"} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage("{\"type\":\"object\",\"additionalProperties\":true}")},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				id, tool := req.Extra.Header.Get(transport.RequestHeader), req.Params.Name
				f.callsMu.Lock()
				if f.calls[id] == nil {
					f.calls[id] = map[string]int{}
				}
				f.calls[id][tool]++
				f.callsMu.Unlock()
				out := node.Result{"node_id": f.id, "instance_id": f.instance, "fixture": true}
				switch tool {
				case "context":
					out["payload"] = payload
				case "read":
					out["content"] = payload
				case "exec":
					out["effects"] = effects.Add(1)
				}
				return &mcp.CallToolResult{
					StructuredContent: out,
					Content:           []mcp.Content{&mcp.TextContent{Text: "fixture"}},
				}, nil
			})
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, PropagateRequestCancellation: true})
	f.handlerMu.Lock()
	f.handler = handler
	f.handlerMu.Unlock()
	return effects
}

func TestGatewayConnectRetryBeforeToolsPreservesLargeResult(t *testing.T) {
	for _, tc := range connectRetryTestTransportErrors() {
		t.Run(tc.name, func(t *testing.T) {
			f := newBoundaryFixture(t, "alpha", false, 101)
			payload := strings.Repeat("original context 中文 🙂\n", 8192)
			connectRetryTestTools(t, f, payload)
			rig := newBoundaryRig(t, false, f)
			f.failDiscover.Store(1) // The SDK falls back to legacy initialize once.
			pinned := rig.g.peers[f.id].client.Transport.(*pinnedTransport)
			base := pinned.base
			var discovers, initializes atomic.Int32
			pinned.base = boundaryRoundTrip(func(req *http.Request) (*http.Response, error) {
				wire, err := boundaryInspect(req)
				if err != nil {
					return nil, err
				}
				switch wire.Method {
				case "server/discover":
					discovers.Add(1)
				case "initialize":
					if initializes.Add(1) == 1 {
						// http.Client wraps io.EOF in *url.Error, as on the real transport.
						return nil, tc.err
					}
				}
				return base.RoundTrip(req)
			})
			id := fmt.Sprintf("%032x", rig.seq.Add(1))
			ctx := context.WithValue(context.Background(), boundaryCallKey{}, id)
			result, err := rig.session.CallTool(ctx, &mcp.CallToolParams{Name: "read", Arguments: map[string]any{
				"work_id": Handle(f.id, f.instance, "work_00000000000000000000000000000001"),
				"path":    "mock-only.txt",
			}})
			if err != nil {
				t.Fatal(err)
			}
			out, err := decode(result)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := out["content"].(string); !ok || got != payload {
				t.Fatal("large read response was truncated or changed")
			}
			if discovers.Load() != 2 || initializes.Load() != 1 {
				t.Fatalf("discover attempts=%d initialize attempts=%d", discovers.Load(), initializes.Load())
			}
			boundaryCheck(t, f, id, false, 1)
		})
	}
}

func TestGatewayConnectRetryNeverReplaysTools(t *testing.T) {
	for _, tc := range connectRetryTestTransportErrors() {
		t.Run(tc.name, func(t *testing.T) {
			for _, failTool := range []string{"context", "exec"} {
				t.Run(failTool, func(t *testing.T) {
					f := newBoundaryFixture(t, "alpha", false, 102)
					effects := connectRetryTestTools(t, f, "")
					rig := newBoundaryRig(t, false, f)
					pinned := rig.g.peers[f.id].client.Transport.(*pinnedTransport)
					base := pinned.base
					var dropped atomic.Bool
					pinned.base = boundaryRoundTrip(func(req *http.Request) (*http.Response, error) {
						wire, err := boundaryInspect(req)
						if err != nil {
							return nil, err
						}
						resp, err := base.RoundTrip(req)
						if err == nil && wire.Method == "tools/call" && wire.Tool == failTool &&
							dropped.CompareAndSwap(false, true) {
							// Headers arrive only after the mock has run. Lose its response
							// with a transport error, while preserving the actual side effect.
							resp.Body.Close()
							return nil, tc.err
						}
						return resp, err
					})
					id := fmt.Sprintf("%032x", rig.seq.Add(1))
					ctx := context.WithValue(context.Background(), boundaryCallKey{}, id)
					result, err := rig.session.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{
						"work_id":      Handle(f.id, f.instance, "work_00000000000000000000000000000001"),
						"operation_id": "fixture-exec-once",
						"command":      "fixture-only-no-shell",
					}})
					if err != nil {
						t.Fatal(err)
					}
					_, toolErr := decode(result)
					var fault *node.Fault
					if !errors.As(toolErr, &fault) || fault.Code != "node_transport_error" {
						t.Fatalf("expected unconfirmed tool result, got %v", toolErr)
					}
					wantExec := 0
					if failTool == "exec" {
						wantExec = 1
					}
					if !dropped.Load() || f.count(id, "context") != 1 ||
						f.count(id, "exec") != wantExec || effects.Load() != int32(wantExec) {
						t.Fatalf("tool replay: context=%d exec=%d effects=%d",
							f.count(id, "context"), f.count(id, "exec"), effects.Load())
					}
					discovers := 0
					for _, wire := range f.rec.forID(id) {
						if wire.Method == "server/discover" {
							discovers++
						}
					}
					if discovers != 1 {
						t.Fatalf("tools/call failure restarted Connect: discover attempts=%d", discovers)
					}
				})
			}
		})
	}
}
