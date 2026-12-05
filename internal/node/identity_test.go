package node

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstanceIdentityPersistsAndDoesNotRetargetWork(t *testing.T) {
	root := t.TempDir()
	config := Config{StateDir: filepath.Join(root, "state"), NodeID: "alpha", Root: root}
	n, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	result, err := n.OpenWork(context.Background(), OpenInput{Path: root, OperationID: "old-work"})
	if err != nil {
		t.Fatal(err)
	}
	w := result["work"].(Work).ID
	instance := n.InstanceID
	if !strings.HasPrefix(instance, "inst_") || len(instance) != 37 {
		t.Fatal("invalid identity", instance)
	}
	n.Close()
	n, err = Open(config)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	if n.InstanceID != instance {
		t.Fatal("restart changed identity")
	}
	if _, err = n.Work(context.Background(), w); err != nil {
		t.Fatal("restart lost work", err)
	}
	other, err := Open(Config{StateDir: filepath.Join(root, "other-state"), NodeID: "alpha", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if other.InstanceID == instance {
		t.Fatal("fresh state reused identity")
	}
	if _, err = other.Work(context.Background(), w); err == nil {
		t.Fatal("fresh state inherited another node's work")
	}
	if _, err = n.Context(context.Background(), ContextInput{NodeID: "beta"}); err == nil {
		t.Fatal("wrong node selector accepted")
	}
	if _, err = n.OpenWork(context.Background(), OpenInput{NodeID: "beta", WorkID: w}); err == nil {
		t.Fatal("wrong node resume accepted")
	}
}
func TestLegacyStateGetsAdditiveInstanceMigration(t *testing.T) {
	root := t.TempDir()
	config := Config{StateDir: filepath.Join(root, "state"), NodeID: "legacy", Root: root}
	n, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	result, err := n.OpenWork(context.Background(), OpenInput{Path: root, OperationID: "existing"})
	if err != nil {
		t.Fatal(err)
	}
	work := result["work"].(Work)
	// Reproduce the previous schema in this isolated test database only.
	if _, err = n.DB.Exec("DELETE FROM meta WHERE key='instance_id'"); err != nil {
		t.Fatal(err)
	}
	n.Close()
	n, err = Open(config)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	if n.InstanceID == "" {
		t.Fatal("migration did not assign identity")
	}
	restored, err := n.Work(context.Background(), work.ID)
	if err != nil || restored.WorkspaceID != work.WorkspaceID {
		t.Fatal("migration changed work", err)
	}
	replay, err := n.OpenWork(context.Background(), OpenInput{Path: root, OperationID: "existing"})
	if err != nil || replay["work"].(Work).ID != work.ID {
		t.Fatal("migration broke operation dedup", err)
	}
}
