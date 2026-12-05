package gateway

import (
	"errors"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"webcode/internal/node"
)

func TestBusyRecoveryFaultRetainsAndRoutesWorkHandle(t *testing.T) {
	workID := "work_" + strings.Repeat("a", 32)
	instanceID := "inst_" + strings.Repeat("b", 32)
	_, err := decode(&mcp.CallToolResult{IsError: true, StructuredContent: map[string]any{
		"error": &node.Fault{Code: "workspace_busy", Message: "test blocker", Details: node.Result{
			"requested_operation_started": false,
			"next_action":                 node.Result{"tool": "job_read", "arguments": node.JobReadInput{WorkID: workID, JobID: "job_blocker", Cursor: 17, WaitMS: 1000}},
		}},
	}})
	var fault *node.Fault
	if !errors.As(err, &fault) || fault.Details == nil {
		t.Fatalf("fault details lost during wire decode: %v", err)
	}
	p := &peer{config: NodeConfig{NodeID: "mac", InstanceID: instanceID}}
	rewrite(fault.Details, p)
	action := fault.Details["next_action"].(map[string]any)
	args := action["arguments"].(map[string]any)
	if args["work_id"] != Handle("mac", instanceID, workID) || args["cursor"] != float64(17) || fault.Details["requested_operation_started"] != false {
		t.Fatalf("wrong fault continuation: %#v", fault.Details)
	}
}
