package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
)

type HTTPSLink struct {
	NodeID        string `json:"node_id"`
	InstanceID    string `json:"instance_id"`
	Endpoint      string `json:"endpoint"`
	Directory     string `json:"directory"`
	NodeConfig    string `json:"node_config"`
	GatewayConfig string `json:"gateway_config"`
	TokenFile     string `json:"token_file"`
}

// PrepareHTTPSLink creates a portable private enrollment bundle. It never
// contacts Cloudflare, modifies a running server, or prints the credential.
func PrepareHTTPSLink(nodeID, instanceID, endpoint, directory string) (result HTTPSLink, err error) {
	u, e := url.Parse(endpoint)
	if e != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || u.Path != "/mcp" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || !nodePattern.MatchString(nodeID) || !instancePattern.MatchString(instanceID) {
		return result, errors.New("provide the existing node/instance identity and a canonical HTTPS /mcp URL")
	}
	if !filepath.IsAbs(directory) {
		return result, errors.New("node-link output must be an absolute new directory")
	}
	if err = os.MkdirAll(filepath.Dir(directory), 0700); err != nil {
		return result, err
	}
	if err = os.Mkdir(directory, 0700); err != nil {
		return result, errors.New("node-link directory already exists or cannot be created; credentials were not overwritten")
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(directory)
		}
	}()
	var random [32]byte
	if _, err = rand.Read(random[:]); err != nil {
		return result, err
	}
	if err = os.WriteFile(filepath.Join(directory, "node.token"), []byte(hex.EncodeToString(random[:])+"\n"), 0600); err != nil {
		return result, err
	}
	documents := map[string]any{
		"node.json":    map[string]any{"allowed_host": u.Host, "node_auth_file": "node.token"},
		"gateway.json": map[string]any{"gateway": Config{Nodes: []NodeConfig{{NodeID: nodeID, InstanceID: instanceID, Endpoint: endpoint, HTTPSAuth: &HTTPSAuthConfig{TokenFile: "node.token"}}}}},
	}
	for name, value := range documents {
		var data []byte
		data, err = json.MarshalIndent(value, "", "  ")
		if err != nil {
			return result, err
		}
		if err = os.WriteFile(filepath.Join(directory, name), append(data, '\n'), 0600); err != nil {
			return result, err
		}
	}
	return HTTPSLink{NodeID: nodeID, InstanceID: instanceID, Endpoint: endpoint, Directory: directory, NodeConfig: filepath.Join(directory, "node.json"), GatewayConfig: filepath.Join(directory, "gateway.json"), TokenFile: filepath.Join(directory, "node.token")}, nil
}
