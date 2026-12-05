package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"webcode/internal/computer"
)

func TestComputerValidatesWorkBeforeConfiguration(t *testing.T) {
	t.Setenv("WEBCODE_COMPUTER", "")
	n := testNode(t)
	_, err := n.ComputerObserve(bg, ComputerObserveInput{WorkID: "missing"})
	code(t, err, "work_not_found")
	_, err = n.ComputerAct(bg, ComputerActInput{WorkID: "missing", OperationID: "not-run"})
	code(t, err, "work_not_found")
}
func TestComputerDisabledIsHonestAndDoesNotCreateDesktopState(t *testing.T) {
	t.Setenv("WEBCODE_COMPUTER", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open-desktop")
	_, err := n.ComputerObserve(bg, ComputerObserveInput{WorkID: w.ID})
	code(t, err, "computer_disabled")
	_, err = n.ComputerAct(bg, ComputerActInput{WorkID: w.ID, OperationID: "no-input"})
	code(t, err, "computer_disabled")
	if _, err = os.Stat(filepath.Join(home, ".local", "share", "webcode", "computer")); !os.IsNotExist(err) {
		t.Fatalf("unexpected state: %v", err)
	}
	out, err := n.Context(context.Background(), ContextInput{})
	if err != nil {
		t.Fatal(err)
	}
	caps := out["capabilities"].(Result)
	if caps["computer_enabled"] != false || caps["computer_permissions"] != "not_probed" {
		t.Fatal(caps)
	}
}
func TestComputerLegacyOperationNeverReplays(t *testing.T) {
	n := testNode(t)
	w := openWork(t, n, filepath.Join(n.Root, "project"), "open-desktop")
	_, err := n.DB.Exec("INSERT INTO operations(id,work_id,kind,fingerprint,state,result,created) VALUES(?,?,'computer_act','old','done','{}',1)", "old-input", w.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = n.ComputerAct(bg, ComputerActInput{WorkID: w.ID, OperationID: "old-input"})
	code(t, err, "legacy_computer_operation")
}
func TestComputerFaultTranslation(t *testing.T) {
	existing := &Fault{Code: "test_existing", Message: "preserve", Retryable: true}
	if computerNodeFault(existing) != existing {
		t.Fatal("node fault lost")
	}
	converted := computerNodeFault(&computer.Fault{Code: "desktop_paused", Message: "operator pause"})
	code(t, converted, "desktop_paused")
	if computerNodeFault(nil) != nil {
		t.Fatal("nil error became error")
	}
	var target *Fault
	if !errors.As(computerNodeFault(errors.New("test")), &target) || target.Code != "computer_failed" {
		t.Fatal("generic fault translation")
	}
}
