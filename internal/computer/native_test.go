package computer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test executable is a synthetic protocol peer, never a desktop controller.
func TestMain(m *testing.M) {
	if mode := os.Getenv("WEBCODE_TEST_NATIVE_MODE"); mode != "" {
		nativeTestPeer(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}
func nativeTestPeer(mode string) {
	if mode == "holdfd" {
		if _, err := os.NewFile(3, "inherited-gate").Stat(); err != nil {
			os.Exit(9)
		}
		_ = os.WriteFile(os.Getenv("WEBCODE_TEST_READY"), []byte("ready"), 0600)
		time.Sleep(10 * time.Second)
		return
	}
	if mode == "sleep" {
		time.Sleep(10 * time.Second)
		return
	}
	if mode == "signal" {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM)
		_ = os.WriteFile(os.Getenv("WEBCODE_TEST_READY"), []byte("ready"), 0600)
		<-signals
		_, _ = io.WriteString(os.Stdout, `{"protocol":1,"completed":0,"error":{"code":"cancelled","message":"Stopped by operator.","retryable":false}}`)
		return
	}
	if mode == "malformed" {
		_, _ = io.WriteString(os.Stdout, "bad JSON with private input")
		return
	}
	if mode == "exit" {
		_, _ = io.WriteString(os.Stderr, "private-input-text-not-to-log")
		os.Exit(7)
	}
	if mode == "overflow" {
		_, _ = io.WriteString(os.Stdout, strings.Repeat("x", (4<<20)+1))
		return
	}
	var in nativeRequest
	if err := json.NewDecoder(os.Stdin).Decode(&in); err != nil {
		os.Exit(8)
	}
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 16, 10)))
	desktop := Desktop{SessionID: "mock-login", FrontPID: 10, FrontApp: "dev.synthetic", ScreenAllowed: true, InputAllowed: true, Display: Display{ID: 1, Width: 16, Height: 10, PixelWidth: 16, PixelHeight: 10}}
	out := nativeResponse{Protocol: 1, Desktop: &desktop, Width: 16, Height: 10, MIME: "image/png", Image: b.Bytes()}
	if in.Op == "act" {
		if in.LockFD != 3 {
			os.Exit(8)
		}
		if _, err := os.NewFile(3, "inherited-gate").Stat(); err != nil {
			os.Exit(8)
		}
		out.Completed = len(in.Actions)
	}
	switch mode {
	case "version":
		out.Protocol = 99
	case "missing":
		out.Desktop = nil
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
	if mode == "trailing" {
		_, _ = io.WriteString(os.Stdout, "not-json")
	}
	if mode == "multiple" {
		_, _ = io.WriteString(os.Stdout, `{}`)
	}
}
func nativePeer(t *testing.T, mode string) *NativeDriver {
	t.Helper()
	t.Setenv("WEBCODE_TEST_NATIVE_MODE", mode)
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d, err := processDriver(path)
	if err != nil {
		t.Fatal(err)
	}
	return d
}
func TestNativeProcessRoundTripAndInheritedFD(t *testing.T) {
	d := nativePeer(t, "normal")
	ctx := context.Background()
	desktop, err := d.Inspect(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	f, err := d.Capture(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = validateFrame(f); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gate, err := takeGate(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	result, err := d.Execute(ctx, desktop, []Action{{Type: "type", Text: "中文 😀 / not a shell command"}}, gate, filepath.Join(dir, "PAUSED"))
	if err != nil || result.Completed != 1 {
		t.Fatalf("%+v %v", result, err)
	}
}
func TestNativeResponseValidation(t *testing.T) {
	for _, mode := range []string{"malformed", "exit", "overflow", "version", "missing", "trailing", "multiple"} {
		t.Run(mode, func(t *testing.T) {
			d := nativePeer(t, mode)
			_, err := d.Inspect(context.Background(), 1)
			if err == nil {
				t.Fatal("accepted invalid response")
			}
			if strings.Contains(err.Error(), "private-input") {
				t.Fatal("private stderr leaked")
			}
		})
	}
}
func waitReady(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(time.Millisecond * 5)
	}
	t.Fatal("child was not ready")
}
func TestInheritedGateSurvivesParentDescriptorClose(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	gate, err := takeGate(dir)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path)
	cmd.Env = append(os.Environ(), "WEBCODE_TEST_NATIVE_MODE=holdfd", "WEBCODE_TEST_READY="+ready)
	cmd.ExtraFiles = []*os.File{gate}
	if err = cmd.Start(); err != nil {
		gate.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	waitReady(t, ready)
	_ = gate.Close()
	other, err := takeGate(dir)
	if err == nil {
		other.Close()
		t.Fatal("desktop lock vanished while helper still held it")
	}
	code(t, err, "desktop_busy")
}
func TestNativeTimeoutIsBounded(t *testing.T) {
	d := nativePeer(t, "sleep")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := d.Inspect(ctx, 1)
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("unbounded cancellation: %v", err)
	}
}
func TestPauseInterruptsNativeSubprocess(t *testing.T) {
	d := nativePeer(t, "signal")
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	t.Setenv("WEBCODE_TEST_READY", ready)
	gate, err := takeGate(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	done := make(chan DispatchResult, 1)
	errCh := make(chan error, 1)
	go func() {
		r, err := d.Execute(context.Background(), Desktop{}, []Action{{Type: "wait", WaitMS: 1}}, gate, filepath.Join(dir, "PAUSED"))
		done <- r
		errCh <- err
	}()
	waitReady(t, ready)
	if err = Pause(dir); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if err = <-errCh; err != nil {
			t.Fatal(err)
		}
		if result.Error == nil || result.Error.Code != "cancelled" {
			t.Fatalf("bad cancelled result %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pause failed to stop native process")
	}
}
func TestBoundedOutputKeepsDraining(t *testing.T) {
	b := &cappedOutput{limit: 10}
	n, err := b.Write(bytes.Repeat([]byte("x"), 100))
	if err != nil || n != 100 || b.Len() != 10 || !b.overflow {
		t.Fatal("output not bounded")
	}
	_, err = b.Write([]byte("more"))
	if err != nil || b.Len() != 10 {
		t.Fatal("stopped draining")
	}
}
func TestNativeConstructorRejectsRelativeOrNonExecutable(t *testing.T) {
	if _, err := processDriver("relative"); err == nil {
		t.Fatal("relative helper")
	}
	path := filepath.Join(t.TempDir(), "helper")
	_ = os.WriteFile(path, []byte("not executable"), 0600)
	if _, err := processDriver(path); err == nil {
		t.Fatal("non-executable helper")
	}
}
func TestPauseWithoutLockAndResumeWithLock(t *testing.T) {
	e, _ := fixture(t)
	gate, err := takeGate(e.cfg.Directory)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	if err = Pause(e.cfg.Directory); err != nil {
		t.Fatal(err)
	}
	err = Resume(e.cfg.Directory)
	code(t, err, "desktop_busy")
}
func TestPrivateStateMode(t *testing.T) {
	e, _ := fixture(t)
	mode, err := os.Stat(e.cfg.Directory)
	if err != nil {
		t.Fatal(err)
	}
	if mode.Mode().Perm() != 0700 {
		t.Fatal(mode.Mode())
	}
	if err = os.Chmod(e.cfg.Directory, 0755); err != nil {
		t.Fatal(err)
	}
	_, err = New(e.cfg)
	code(t, err, "state_not_private")
}
func TestNilConfig(t *testing.T) {
	_, err := New(Config{})
	if err == nil {
		t.Fatal("accepted empty configuration")
	}
	if !errors.As(err, new(*Fault)) {
		t.Fatal(err)
	}
}
