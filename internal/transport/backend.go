package transport

import (
	"context"
	"webcode/internal/node"
)

// Backend is shared by local nodes and the thin MCP gateway. Transport sessions
// are never used as work selectors. Every side effect retains its operation ID.
type Backend interface {
	Context(context.Context, node.ContextInput) (node.Result, error)
	OpenWork(context.Context, node.OpenInput) (node.Result, error)
	Read(context.Context, node.ReadInput) (node.Result, error)
	Search(context.Context, node.SearchInput) (node.Result, error)
	Write(context.Context, node.WriteInput) (node.Result, error)
	Edit(context.Context, node.EditInput) (node.Result, error)
	Exec(context.Context, node.ExecInput) (node.Result, error)
	ReadJob(context.Context, node.JobReadInput) (node.Result, error)
	Input(context.Context, node.JobInput) (node.Result, error)
	Cancel(context.Context, node.CancelInput) (node.Result, error)
	Checkpoint(context.Context, node.CheckpointInput) (node.Result, error)
	ComputerObserve(context.Context, node.ComputerObserveInput) (node.Result, error)
	ComputerAct(context.Context, node.ComputerActInput) (node.Result, error)
}
