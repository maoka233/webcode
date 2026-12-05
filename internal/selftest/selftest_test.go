package selftest

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var testBinary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "webcode-native-binary-")
	if err != nil {
		panic(err)
	}
	testBinary = filepath.Join(dir, "webcode")
	if runtime.GOOS == "windows" {
		testBinary += ".exe"
	}
	args := []string{"build", "-o", testBinary}
	if os.Getenv("RN_NEXT_RUNNER_RACE") == "1" {
		args = append(args, "-race")
	}
	args = append(args, "../../cmd/webcode")
	c := exec.Command("go", args...)
	c.Stdout = os.Stderr
	c.Stderr = os.Stderr
	if err = c.Run(); err != nil {
		os.RemoveAll(dir)
		os.Exit(1)
	}
	status := m.Run()
	os.RemoveAll(dir)
	os.Exit(status)
}
func TestNativeCLIExecutesWholeIsolatedTopology(t *testing.T) {
	root := filepath.Join(t.TempDir(), "native result with spaces")
	ctx, cancel := context.WithTimeout(context.Background(), 160*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, testBinary, "selftest", "--out", root)
	out, err := cmd.CombinedOutput()
	if err != nil {
		b, _ := os.ReadFile(filepath.Join(root, "report.json"))
		n, _ := os.ReadFile(filepath.Join(root, "node.log"))
		g, _ := os.ReadFile(filepath.Join(root, "gateway.log"))
		if len(n) > 3000 {
			n = n[len(n)-3000:]
		}
		if len(g) > 3000 {
			g = g[len(g)-3000:]
		}
		t.Fatalf("selftest: %v\n%s\nreport=%s\nnode=%s\ngateway=%s", err, out, b, n, g)
	}
	var report Report
	if err = json.Unmarshal(out, &report); err != nil {
		t.Fatal(err, string(out))
	}
	if report.Status != "passed" || report.OS != runtime.GOOS || report.Arch != runtime.GOARCH || report.Hostname == "" || report.ExecutableSHA256 == "" || len(report.JobIDs) != 6 {
		t.Fatalf("incomplete native evidence: %#v", report)
	}
	if len(report.Steps) != 15 {
		t.Fatalf("unexpected number of acceptance checks: %d", len(report.Steps))
	}
	for _, step := range report.Steps {
		if !step.Passed {
			t.Fatalf("false success: %s", step.Name)
		}
	}
	saved, err := os.ReadFile(filepath.Join(root, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted Report
	if err = json.Unmarshal(saved, &persisted); err != nil || persisted.WorkID != report.WorkID || persisted.Status != "passed" {
		t.Fatal("CLI report differs from durable evidence", err)
	}
	// A second run at the same path MUST refuse to reuse keys, state or evidence.
	repeat := exec.CommandContext(ctx, testBinary, "selftest", "--out", root)
	if err = repeat.Run(); err == nil {
		t.Fatal("selftest reused an existing output directory")
	}
	after, _ := os.ReadFile(filepath.Join(root, "report.json"))
	if string(after) != string(saved) {
		t.Fatal("previous evidence overwritten")
	}
}
func TestSelftestFailuresAreRecordedWithoutTouchingExistingState(t *testing.T) {
	t.Run("existing", func(t *testing.T) {
		root := t.TempDir()
		sentinel := filepath.Join(root, "sentinel")
		os.WriteFile(sentinel, []byte("keep"), 0600)
		report, err := Run(context.Background(), testBinary, root)
		if err == nil || report.Status != "failed" || report.Error == "" {
			t.Fatal("refusal not reported as failed")
		}
		b, _ := os.ReadFile(sentinel)
		if string(b) != "keep" {
			t.Fatal("existing data changed")
		}
		entries, _ := os.ReadDir(root)
		if len(entries) != 1 {
			t.Fatal("wrote into existing directory")
		}
	})
	t.Run("relative", func(t *testing.T) {
		report, err := Run(context.Background(), testBinary, "relative")
		if err == nil || report.Status != "failed" {
			t.Fatal("relative output accepted")
		}
	})
	t.Run("missing_executable", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "failure")
		report, err := Run(context.Background(), filepath.Join(t.TempDir(), "missing"), root)
		if err == nil || report.Status != "failed" {
			t.Fatal("missing executable passed")
		}
		b, e := os.ReadFile(filepath.Join(root, "report.json"))
		if e != nil || !strings.Contains(string(b), `"status": "failed"`) {
			t.Fatal("failure report missing", e)
		}
	})
}
func TestPKICLIValidatesAndDoesNotPrintSecrets(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, testBinary, args...).CombinedOutput()
	}
	ca := filepath.Join(root, "ca")
	out, err := run("pki", "init", "--out", ca)
	if err != nil {
		t.Fatal(err, string(out))
	}
	if strings.Contains(string(out), "PRIVATE KEY") {
		t.Fatal("private key on stdout")
	}
	request := filepath.Join(root, "request")
	out, err = run("pki", "request", "--out", request, "--role", "node", "--name", "rn", "--hosts", "127.0.0.1")
	if err != nil {
		t.Fatal(err, string(out))
	}
	signed := filepath.Join(root, "signed")
	out, err = run("pki", "issue", "--ca", ca, "--csr", filepath.Join(request, "identity.csr"), "--out", signed, "--role", "node", "--name", "rn", "--hosts", "127.0.0.1")
	if err != nil {
		t.Fatal(err, string(out))
	}
	out, err = run("pki", "inspect", "--file", filepath.Join(signed, "identity.pem"))
	if err != nil || !strings.Contains(string(out), "spiffe://rn-next/node/rn") {
		t.Fatal(err, string(out))
	}
	if out, err = run("pki", "inspect", "--file", filepath.Join(request, "identity.key")); err == nil || strings.Contains(string(out), "BEGIN PRIVATE KEY") {
		t.Fatal("private inspect did not refuse safely")
	}
	for _, args := range [][]string{{"pki"}, {"pki", "unknown"}, {"pki", "init", "--role", "node"}, {"pki", "request", "--out", filepath.Join(root, "bad"), "--role", "node", "--name", "rn"}, {"selftest", "--out", filepath.Join(root, "bad"), "extra"}} {
		if _, err = run(args...); err == nil {
			t.Fatalf("invalid command accepted: %v", args)
		}
	}
}
