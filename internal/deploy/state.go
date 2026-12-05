package deploy

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type State struct {
	Schema         int       `json:"schema"`
	InstallationID string    `json:"installation_id"`
	Binding        string    `json:"binding"`
	Profile        Profile   `json:"profile"`
	Current        string    `json:"current,omitempty"`
	Previous       string    `json:"previous,omitempty"`
	Pending        string    `json:"pending,omitempty"`
	Phase          string    `json:"phase"`
	TunnelID       string    `json:"tunnel_id,omitempty"`
	TunnelName     string    `json:"tunnel_name,omitempty"`
	DNSID          string    `json:"dns_id,omitempty"`
	IssuerDNSID    string    `json:"issuer_dns_id,omitempty"`
	IngressHash    string    `json:"ingress_hash,omitempty"`
	Updated        time.Time `json:"updated"`
	LastError      string    `json:"last_error,omitempty"`
}

type Runtime struct {
	Application   string            `json:"application"`
	Name          string            `json:"name"`
	Binary        string            `json:"binary"`
	Args          []string          `json:"args"`
	Environment   map[string]string `json:"environment,omitempty"`
	Cloudflared   string            `json:"cloudflared"`
	TunnelArgs    []string          `json:"tunnel_args"`
	Origin        string            `json:"origin"`
	IssuerOrigin  string            `json:"issuer_origin,omitempty"`
	OriginCA      string            `json:"origin_ca,omitempty"`
	PublicURL     string            `json:"public_url"`
	IssuerURL     string            `json:"issuer_url,omitempty"`
	ExpectedTools []string          `json:"expected_tools,omitempty"`
}

func hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func randomID() string {
	b := make([]byte, 12)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func binding(p Profile) string {
	b, _ := json.Marshal(struct {
		App, Name, Dir, Scope, URL, Issuer, Listen, Metrics, IssuerListen, Mode, Account, Zone, Role, Node, Root string
	}{p.Application, p.Name, p.Directory, p.Scope, p.PublicURL, p.IssuerURL, p.Listen, p.MetricsListen, p.IssuerListen, p.Tunnel.Mode, p.Tunnel.AccountID, p.Tunnel.ZoneID, p.Role, p.NodeID, p.WorkspaceRoot})
	return hash(b)
}
func atomicFile(path string, b []byte, mode os.FileMode) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".pending-")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if e = f.Chmod(mode); e != nil {
		f.Close()
		return e
	}
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	return os.Rename(tmp, path)
}
func writeJSON(path string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return atomicFile(path, append(b, '\n'), 0600)
}
func (s *State) save() error {
	s.Updated = time.Now().UTC()
	return writeJSON(filepath.Join(s.Profile.Directory, "installation.json"), s)
}
func openState(p Profile) (*State, func(), error) {
	if e := p.Validate(); e != nil {
		return nil, nil, e
	}
	existing := true
	if _, e := os.Lstat(p.Directory); os.IsNotExist(e) {
		existing = false
		if e = os.MkdirAll(p.Directory, 0700); e != nil {
			return nil, nil, e
		}
	} else if e != nil {
		return nil, nil, e
	}
	info, e := os.Lstat(p.Directory)
	if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errors.New("install directory must be a real private directory")
	}
	if info.Mode().Perm()&0077 != 0 && os.PathSeparator != '\\' {
		return nil, nil, errors.New("installation directory must have mode 0700")
	}
	lock := filepath.Join(p.Directory, "install.lock")
	if e = os.Mkdir(lock, 0700); e != nil {
		return nil, nil, errors.New("another installer or a stale install.lock exists; inspect before retrying")
	}
	unlock := func() { os.Remove(lock) }
	fail := func(e error) (*State, func(), error) { unlock(); return nil, nil, e }
	path := filepath.Join(p.Directory, "installation.json")
	s := &State{}
	e = readJSON(path, s, 256<<10)
	if e != nil && !os.IsNotExist(e) {
		return fail(e)
	}
	if os.IsNotExist(e) {
		if existing {
			entries, _ := os.ReadDir(p.Directory)
			if len(entries) != 1 {
				return fail(errors.New("refusing to adopt a nonempty directory without an installation manifest"))
			}
		}
		s = &State{Schema: 1, InstallationID: randomID(), Binding: binding(p), Profile: p, Phase: "initialized"}
		if e = s.save(); e != nil {
			return fail(e)
		}
	} else if s.Schema != 1 || s.Binding != binding(p) {
		return fail(errors.New("installation belongs to a different app, host, scope or workspace; do not retarget it"))
	}
	for _, name := range []string{"releases", "state", "logs", "issuer"} {
		if e = os.MkdirAll(filepath.Join(p.Directory, name), 0700); e != nil {
			return fail(e)
		}
	}
	s.Profile = p
	return s, unlock, nil
}
func loadState(root string) (*State, error) {
	var s State
	if !filepath.IsAbs(root) {
		return nil, errors.New("absolute directory required")
	}
	if e := readJSON(filepath.Join(root, "installation.json"), &s, 256<<10); e != nil {
		return nil, e
	}
	if s.Schema != 1 || s.Profile.Directory != root || s.Binding != binding(s.Profile) {
		return nil, errors.New("invalid installation manifest")
	}
	return &s, nil
}
func runtimeFile(root, rev string) string {
	return filepath.Join(root, "releases", rev, "runtime.json")
}
func loadRuntime(root, rev string) (Runtime, error) {
	var r Runtime
	if len(rev) != 64 {
		return r, errors.New("invalid release reference")
	}
	if _, e := hex.DecodeString(rev); e != nil {
		return r, e
	}
	e := readJSON(runtimeFile(root, rev), &r, 512<<10)
	return r, e
}
func pointer(root, rev string) error {
	return atomicFile(filepath.Join(root, "current-release"), []byte(rev+"\n"), 0600)
}
func currentRelease(root string) (string, error) {
	b, e := privateRead(filepath.Join(root, "current-release"), 128)
	if e != nil {
		return "", e
	}
	return string(bytesTrim(b)), nil
}
func bytesTrim(b []byte) []byte {
	i, j := 0, len(b)
	for i < j && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
		i++
	}
	for j > i && (b[j-1] == ' ' || b[j-1] == '\n' || b[j-1] == '\r' || b[j-1] == '\t') {
		j--
	}
	return b[i:j]
}
func rootError(stage string, e error) error { return fmt.Errorf("%s: %w", stage, e) }
