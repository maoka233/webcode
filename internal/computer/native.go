package computer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

type NativeDriver struct{ Path string }

func NewNativeDriver(path string) (*NativeDriver, error) {
	if runtime.GOOS != "darwin" {
		return nil, fault("computer_unsupported", "native computer use requires macOS 14 or later; Linux is only a core-test host")
	}
	return processDriver(path)
}
func processDriver(path string) (*NativeDriver, error) {
	if !filepath.IsAbs(path) {
		return nil, fault("invalid_helper", "native helper must be an explicit absolute executable path")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return nil, fault("invalid_helper", "helper is not an executable regular file")
	}
	return &NativeDriver{Path: path}, nil
}

type nativeRequest struct {
	Protocol  int      `json:"protocol"`
	Op        string   `json:"op"`
	DisplayID uint32   `json:"display_id,omitempty"`
	Expected  *Desktop `json:"expected,omitempty"`
	Actions   []Action `json:"actions,omitempty"`
	PausePath string   `json:"pause_path,omitempty"`
	ParentPID int      `json:"parent_pid"`
	LockFD    int      `json:"lock_fd,omitempty"`
}
type nativeResponse struct {
	Protocol  int               `json:"protocol"`
	Desktop   *Desktop          `json:"desktop,omitempty"`
	Width     int               `json:"width,omitempty"`
	Height    int               `json:"height,omitempty"`
	MIME      string            `json:"mime_type,omitempty"`
	Image     []byte            `json:"image,omitempty"`
	Completed int               `json:"completed"`
	MouseHold *MouseHoldReceipt `json:"mouse_hold,omitempty"`
	Error     *Fault            `json:"error,omitempty"`
}
type cappedOutput struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (b *cappedOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - b.Len()
	if remaining > 0 {
		q := p
		if len(q) > remaining {
			q = q[:remaining]
		}
		_, _ = b.Buffer.Write(q)
	}
	if n > remaining {
		b.overflow = true
	}
	return n, nil
}
func (d *NativeDriver) call(ctx context.Context, r nativeRequest, gate *os.File) (nativeResponse, error) {
	var out nativeResponse
	if err := ctx.Err(); err != nil {
		return out, err
	}
	r.Protocol = 1
	r.ParentPID = os.Getpid()
	if gate != nil {
		r.LockFD = 3
	}
	b, err := json.Marshal(r)
	if err != nil {
		return out, err
	}
	if len(b) > 64*1024 {
		return out, fault("input_too_large", "native request exceeds 64 KiB")
	}
	ctx, cancel := context.WithTimeout(ctx, nativeActionTimeout(r.Actions))
	defer cancel()
	cmd := exec.CommandContext(ctx, d.Path)
	cmd.Stdin = bytes.NewReader(b)
	configureCancellation(cmd)
	if gate != nil {
		inheritGate(cmd, gate)
	}
	// No shell, no environment-based executable lookup, no typed text in argv/logs.
	stdout := &cappedOutput{limit: 4 << 20}
	stderr := &cappedOutput{limit: 4096}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	stopped := make(chan struct{})
	watchDone := make(chan struct{})
	if r.Op == "act" {
		go func() {
			defer close(watchDone)
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopped:
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, err := os.Stat(r.PausePath); err == nil || !os.IsNotExist(err) {
						cancel()
						return
					}
				}
			}
		}()
	} else {
		close(watchDone)
	}
	err = cmd.Run()
	close(stopped)
	<-watchDone
	// Child output can include private text if an unexpected executable was chosen;
	// never incorporate stdout/stderr in errors sent back to the model or log.
	if err != nil && (ctx.Err() == nil || stdout.Len() == 0) {
		return out, fault("native_process_failed", fmt.Sprintf("native helper did not finish normally (%T); input outcome may be unknown", err))
	}
	if stdout.overflow {
		return out, fault("native_output_too_large", "native helper output exceeded 4 MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&out); err != nil {
		return out, fault("invalid_native_result", "native helper returned malformed JSON")
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		return out, fault("invalid_native_result", "native helper returned multiple JSON values")
	}
	if out.Protocol != 1 {
		return out, fault("native_protocol_mismatch", "unsupported native helper protocol")
	}
	if out.Error != nil && r.Op != "act" {
		return out, out.Error
	}
	return out, nil
}
func (d *NativeDriver) Inspect(ctx context.Context, display uint32) (Desktop, error) {
	r, err := d.call(ctx, nativeRequest{Op: "inspect", DisplayID: display}, nil)
	if err != nil {
		return Desktop{}, err
	}
	if r.Desktop == nil {
		return Desktop{}, fault("invalid_native_result", "helper omitted desktop metadata")
	}
	return *r.Desktop, nil
}
func (d *NativeDriver) Capture(ctx context.Context, display uint32) (Frame, error) {
	r, err := d.call(ctx, nativeRequest{Op: "capture", DisplayID: display}, nil)
	if err != nil {
		return Frame{}, err
	}
	if r.Desktop == nil {
		return Frame{}, fault("invalid_native_result", "helper omitted desktop metadata")
	}
	return Frame{Desktop: *r.Desktop, Width: r.Width, Height: r.Height, MIME: r.MIME, Image: r.Image}, nil
}
func (d *NativeDriver) Execute(ctx context.Context, expected Desktop, actions []Action, gate *os.File, pause string) (DispatchResult, error) {
	r, err := d.call(ctx, nativeRequest{Op: "act", Expected: &expected, Actions: actions, PausePath: pause}, gate)
	if len(actions) == 1 && actions[0].Type == "long_press" && err == nil {
		h := r.MouseHold
		button := actions[0].Button
		if button == "" {
			button = "left"
		}
		if h != nil && (h.RequestedMS != mouseHoldMS(actions[0]) || h.Button != button || !finite(h.ElapsedMS) || h.ElapsedMS < 0 || !h.Released) {
			err = fault("invalid_native_hold_result", "mouse release was not confirmed; do not repeat the operation")
		}
		if r.Completed > 0 && (h == nil || h.Interrupted || h.ElapsedMS+1 < float64(mouseHoldMS(actions[0]))) {
			err = fault("invalid_native_hold_result", "helper did not confirm the requested hold duration")
		}
	}
	return DispatchResult{Completed: r.Completed, Error: r.Error, MouseHold: r.MouseHold}, err
}
