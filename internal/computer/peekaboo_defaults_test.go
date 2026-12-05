package computer

import (
	"context"
	"strings"
	"testing"
)

func TestPeekabooNoArgumentsPreservesDesktopScreenshot(t *testing.T) {
	e, _, _, commands := peekFixture(t)
	in := ObserveInput{WorkID: "work_test"}
	if _, err := e.ObserveResult(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	cmd := strings.Join((*commands)[0], " ")
	if !strings.Contains(cmd, "--mode screen") || !strings.Contains(cmd, "--no-elements") || strings.Contains(cmd, "--app") {
		t.Fatalf("wrong legacy screenshot contract: %s", cmd)
	}
	if in.Arguments != nil {
		t.Fatal("mutated caller arguments")
	}
}

func TestPeekabooExplicitTargetStillReturnsSemanticObservation(t *testing.T) {
	e, _, _, commands := peekFixture(t)
	if _, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: "see", Arguments: map[string]any{"app": "dev.test", "window_id": 42}}); err != nil {
		t.Fatal(err)
	}
	cmd := strings.Join((*commands)[0], " ")
	if strings.Contains(cmd, "--no-elements") || strings.Contains(cmd, "--mode screen") || !strings.Contains(cmd, "--window-id 42") {
		t.Fatalf("explicit semantic target changed: %s", cmd)
	}
}
