package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"webcode/internal/computer"
)

// The tools have a stable contract; native execution is explicitly enabled.
// Shared desktop state is OS-user-wide, not scoped to a workspace/node StateDir.
func (n *Node) computerEngine(backend string) (*computer.Engine, error) {
	if os.Getenv("WEBCODE_COMPUTER") != "1" {
		return nil, fail("computer_disabled", "enable WEBCODE_COMPUTER=1 on the selected node and configure its native helper")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	cfg := computer.Config{
		Directory:    filepath.Join(home, ".local", "share", "webcode", "computer"),
		Namespace:    n.NodeID + ":" + n.InstanceID,
		ValidateWork: func(ctx context.Context, workID string) error { _, err := n.Work(ctx, workID); return err },
	}
	cfg.Power = computer.NewDisplayPower(os.Getenv("WEBCODE_COMPUTER_HELPER"), cfg.Directory)
	if backend == "" {
		backend = computerBackend()
	}
	switch backend {
	case "peekaboo":
		cfg.Peekaboo, err = computer.NewPeekaboo(os.Getenv("WEBCODE_PEEKABOO_CLI"), os.Getenv("WEBCODE_PEEKABOO_SOCKET"), filepath.Join(cfg.Directory, "peekaboo-captures"))
	case "native":
		cfg.Driver, err = computer.NewNativeDriver(os.Getenv("WEBCODE_COMPUTER_HELPER"))
	default:
		return nil, fail("unknown_computer_backend", "backend must be peekaboo or native")
	}
	if err != nil {
		return nil, computerNodeFault(err)
	}
	return computer.New(cfg)
}
func computerBackend() string {
	b := os.Getenv("WEBCODE_COMPUTER_BACKEND")
	if b == "" {
		return "native"
	}
	return b
}
func computerNodeFault(err error) error {
	if err == nil {
		return nil
	}
	var nativeFault *Fault
	if errors.As(err, &nativeFault) {
		return nativeFault
	}
	f := computer.AsFault(err)
	out := &Fault{Code: f.Code, Message: f.Message, Retryable: f.Retryable}
	if f.Code == "display_unavailable" {
		out.Details = Result{"recovery": "No active selected display was available to the native helper. Check that the Mac has an awake display and an unlocked interactive session, then observe again. This error alone does not establish a permission failure; no input was sent."}
	}
	return out
}
func (n *Node) ComputerObserve(ctx context.Context, in ComputerObserveInput) (Result, error) {
	if _, err := n.Work(ctx, in.WorkID); err != nil {
		return nil, err
	}
	e, err := n.computerEngine(in.Backend)
	if err != nil {
		return nil, computerNodeFault(err)
	}
	out, err := e.ObserveResult(ctx, in)
	if err != nil {
		return nil, computerNodeFault(err)
	}
	out["node_id"] = n.NodeID
	out["instance_id"] = n.InstanceID
	return out, nil
}
func (n *Node) ComputerAct(ctx context.Context, in ComputerActInput) (Result, error) {
	if _, err := n.Work(ctx, in.WorkID); err != nil {
		return nil, err
	}
	// Never replay an ID recorded by the previous, uncommitted prototype.
	var legacy int
	if err := n.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM operations WHERE id=? AND kind='computer_act'", in.OperationID).Scan(&legacy); err != nil {
		return nil, err
	}
	if legacy != 0 {
		return nil, fail("legacy_computer_operation", "this operation was recorded by the earlier desktop prototype; inspect its recorded result instead of replaying it")
	}
	e, err := n.computerEngine(in.Backend)
	if err != nil {
		return nil, computerNodeFault(err)
	}
	out, err := e.ActResult(ctx, in)
	if err != nil {
		return out, computerNodeFault(err)
	}
	out["work_id"] = in.WorkID
	out["node_id"] = n.NodeID
	out["instance_id"] = n.InstanceID
	// Preserve partial/unknown evidence through gateways, like a failed job_read.
	// Input dispatch is never application success; model must inspect the result.
	if err != nil {
		out["error"] = computer.AsFault(err)
	}
	return out, nil
}
