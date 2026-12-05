package computer

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

type desktopState struct {
	Generation uint64 `json:"generation"`
	Owner      string `json:"owner,omitempty"`
	UntilMS    int64  `json:"until_ms,omitempty"`
}
type operationRecord struct {
	Fingerprint string `json:"fingerprint"`
	Status      string `json:"status"` // pending or done
	CreatedAtMS int64  `json:"created_at_ms"`
	Result      Result `json:"result"`
}

func New(c Config) (*Engine, error) {
	if (c.Driver == nil && c.Peekaboo == nil) || (c.Driver != nil && c.Peekaboo != nil) || c.ValidateWork == nil {
		return nil, fault("invalid_config", "driver and work validator are required")
	}
	if err := requireID(c.Namespace); err != nil {
		return nil, err
	}
	if c.Directory == "" || !filepath.IsAbs(c.Directory) {
		return nil, fault("invalid_config", "an explicit absolute shared desktop state directory is required")
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	for _, p := range []string{c.Directory, filepath.Join(c.Directory, "operations"), filepath.Join(c.Directory, "observations")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			return nil, err
		}
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if st.Mode().Perm()&0077 != 0 {
			return nil, fault("state_not_private", "desktop state directory must be private (0700)")
		}
	}
	real, err := filepath.EvalSymlinks(c.Directory)
	if err != nil {
		return nil, err
	}
	c.Directory = real
	return &Engine{cfg: c}, nil
}
func (e *Engine) nowMS() int64             { return e.cfg.Clock().UnixMilli() }
func (e *Engine) owner(work string) string { return e.cfg.Namespace + ":" + work }
func (e *Engine) observationPath(work string) string {
	return filepath.Join(e.cfg.Directory, "observations", hash(e.owner(work))+".json")
}
func (e *Engine) operationPath(id string) string {
	return filepath.Join(e.cfg.Directory, "operations", hash([]string{e.cfg.Namespace, id})+".json")
}
func (e *Engine) stopPath() string { return filepath.Join(e.cfg.Directory, "PAUSED") }
func (e *Engine) paused() bool {
	_, err := os.Stat(e.stopPath())
	return !errors.Is(err, os.ErrNotExist)
}
func readJSON(path string, out any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 128*1024+1))
	if err != nil {
		return err
	}
	if len(b) > 128*1024 {
		return fault("state_corrupt", "desktop record exceeds bounds")
	}
	if err = json.Unmarshal(b, out); err != nil {
		return formatError("state_corrupt", err)
	}
	return nil
}

// Temp file + fsync + rename + directory fsync. A missing final result leaves a
// pending record; it is never treated as permission to execute the same input again.
func writeJSON(path string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func (e *Engine) state() (desktopState, error) {
	var s desktopState
	err := readJSON(filepath.Join(e.cfg.Directory, "desktop.json"), &s)
	if errors.Is(err, os.ErrNotExist) {
		return desktopState{Generation: 1}, nil
	}
	if err == nil && s.Generation == 0 {
		return s, fault("state_corrupt", "desktop generation is missing")
	}
	return s, err
}
func (e *Engine) saveState(s desktopState) error {
	return writeJSON(filepath.Join(e.cfg.Directory, "desktop.json"), s)
}
func (e *Engine) operationCapacity() error {
	f, err := os.Open(filepath.Join(e.cfg.Directory, "operations"))
	if err != nil {
		return err
	}
	defer f.Close()
	entries, err := f.ReadDir(MaxOperations + 1)
	if err != nil && err != io.EOF {
		return err
	}
	if len(entries) >= MaxOperations {
		return fault("operation_capacity", "desktop journal is full; retain deduplication records and arrange explicit operator archival")
	}
	return nil
}

// Pause is an operator control that does not wait behind the running batch lock.
// Both Go and Swift execution paths check the sentinel. No code here removes it
// automatically; resuming requires the explicit local Resume operator call.
func Pause(directory string) error {
	if !filepath.IsAbs(directory) {
		return fault("invalid_config", "absolute shared state directory required")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(directory, "PAUSED"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString("Paused by local operator. Resume explicitly after inspecting the desktop.\n")
	if err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	return ce
}
func Resume(directory string) error {
	g, err := takeGate(directory)
	if err != nil {
		return err
	}
	defer g.Close()
	var s desktopState
	err = readJSON(filepath.Join(directory, "desktop.json"), &s)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if errors.Is(err, os.ErrNotExist) {
		s.Generation = 1
	} else if s.Generation == 0 {
		return fault("state_corrupt", "desktop generation is missing")
	}
	s.Generation++
	s.Owner = ""
	s.UntilMS = 0
	if err = writeJSON(filepath.Join(directory, "desktop.json"), s); err != nil {
		return err
	}
	if err = os.Remove(filepath.Join(directory, "PAUSED")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
