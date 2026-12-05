package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/config"
	"webcode/internal/gateway"
	"webcode/internal/node"
	"webcode/internal/transport"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err := run(os.Args[1:]); err != nil {
		slog.Error("webcode stopped", "error", err)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: webcode serve|gateway|node-link|identity|pki|selftest|deploy|runner|version; gateway requires --config, nodes require --state")
	}
	if args[0] == "version" {
		fmt.Println(node.Version)
		return nil
	}
	mode := args[0]
	if mode == "node-link" {
		return runNodeLink(args[1:])
	}
	if mode == "pki" {
		return runPKI(args[1:])
	}
	if mode == "selftest" {
		return runSelftest(args[1:])
	}
	if mode == "deploy" {
		return runDeploy(args[1:])
	}
	if mode != "serve" && mode != "runner" && mode != "gateway" && mode != "identity" {
		return errors.New("unknown subcommand")
	}
	flags := flag.NewFlagSet(mode, flag.ContinueOnError)
	state := flags.String("state", "", "absolute private node state directory")
	nodeID := flags.String("node", "", "stable node alias, required for first initialization")
	root := flags.String("root", "", "workspace parent, required for first initialization")
	listen := flags.String("listen", "127.0.0.1:7331", "HTTP listener; non-loopback requires TLS, authentication and canonical Host")
	stdio := flags.Bool("stdio", false, "standard MCP stdin/stdout transport; no HTTP authentication")
	job := flags.String("job", "", "internal runner's persisted job ID")
	configPath := flags.String("config", "", "absolute JSON configuration path; required for gateway")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if mode == "runner" || mode == "identity" {
		if *configPath != "" || *stdio {
			return errors.New("runner/identity does not accept HTTP configuration or stdio")
		}
		if *state == "" || !filepath.IsAbs(*state) {
			return errors.New("absolute --state is required")
		}
		if mode == "runner" && *job == "" {
			return errors.New("runner requires --job")
		}
		n, err := node.Open(node.Config{StateDir: *state, NodeID: *nodeID, Root: *root})
		if err != nil {
			return err
		}
		defer n.Close()
		if mode == "runner" {
			return n.RunJob(*job)
		}
		return json.NewEncoder(os.Stdout).Encode(node.Result{"node_id": n.NodeID, "instance_id": n.InstanceID, "root": n.Root, "version": node.Version})
	}
	if *job != "" {
		return errors.New("--job is only valid for runner")
	}
	settings, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if mode == "gateway" {
		if settings.Gateway == nil {
			return errors.New("gateway requires --config with explicit gateway.nodes")
		}
		if *state != "" || *nodeID != "" || *root != "" {
			return errors.New("gateway has no node state/root; configure target nodes explicitly")
		}
	} else {
		if settings.Gateway != nil {
			return errors.New("serve does not accept gateway configuration")
		}
		if *state == "" || !filepath.IsAbs(*state) {
			return errors.New("absolute --state is required")
		}
	}
	if *stdio && (settings.OAuth != nil || settings.TLS != nil || settings.JWKSCAFile != "" || settings.AllowedHost != "" || settings.NodeAuthFile != "" || settings.DirectLinkFile != "") {
		return errors.New("HTTP authentication configuration cannot be silently ignored with --stdio")
	}
	options, tlsConfig, err := settings.HTTPOptions()
	if err != nil {
		return err
	}
	if !*stdio {
		if err = config.ValidateBind(*listen, options, tlsConfig); err != nil {
			return err
		}
	}
	var backend transport.Backend
	if mode == "gateway" {
		g, err := gateway.New(*settings.Gateway)
		if err != nil {
			return err
		}
		defer g.Close()
		backend = g
		options.Gateway = true
	} else {
		n, err := node.Open(node.Config{StateDir: *state, NodeID: *nodeID, Root: *root})
		if err != nil {
			return err
		}
		defer n.Close()
		backend = n
		options.NodeID = n.NodeID
		options.InstanceID = n.InstanceID
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *stdio {
		return transport.Server(backend).Run(ctx, &mcp.StdioTransport{})
	}
	return serveHTTP(ctx, *listen, transport.HTTPHandler(backend, options), tlsConfig, mode, options.NodeID)
}
func serveHTTP(ctx context.Context, address string, handler http.Handler, tlsConfig *tls.Config, mode, nodeID string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	if tlsConfig != nil {
		listener = tls.NewListener(listener, tlsConfig)
	}
	server := &http.Server{Handler: handler, TLSConfig: tlsConfig, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32768}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	slog.Info("service.listening", "mode", mode, "node_id", nodeID, "address", listener.Addr().String(), "tls", tlsConfig != nil, "version", node.Version)
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutdown, stop := context.WithTimeout(context.Background(), 6*time.Second)
	defer stop()
	if err = server.Shutdown(shutdown); err != nil {
		_ = server.Close()
	}
	return err
}
