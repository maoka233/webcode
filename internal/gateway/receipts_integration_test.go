package gateway_test

import (
	"fmt"
	"strings"
	"testing"
)

func TestGatewayReadOnlyReceiptsKeepPinnedWorkAndCursor(t *testing.T) {
	a := makeNode(t, "alpha", nil)
	_, _, s := newGateway(t, a)
	w := openWork(t, s, a, "open")
	for i := 0; i < 11; i++ {
		call(t, s, "write", map[string]any{"work_id": w, "operation_id": fmt.Sprintf("receipt-%02d", i), "path": fmt.Sprintf("file-%d", i), "content": "ok"})
	}
	r := call(t, s, "context", map[string]any{"query": "work:" + w})
	if r["work"].(map[string]any)["work_id"] != w || r["read_only_recovery"] != true {
		t.Fatalf("wrong pinned recovery: %#v", r)
	}
	page := r["operations"].(map[string]any)
	if page["has_more"] != true {
		t.Fatal("missing older operation page")
	}
	args := page["next_action"].(map[string]any)["arguments"].(map[string]any)
	if !strings.HasPrefix(args["query"].(string), "work:"+w+" before:") || args["node_id"] != "alpha" {
		t.Fatalf("cursor lost node pin: %#v", args)
	}
	older := call(t, s, "context", args)
	if older["work"].(map[string]any)["work_id"] != w {
		t.Fatal("cursor selected different work")
	}
	for _, item := range older["operations"].(map[string]any)["items"].([]any) {
		if item.(map[string]any)["work_id"] != w {
			t.Fatal("receipt leaked local unpinned handle")
		}
	}
	selected := call(t, s, "context", map[string]any{"node_id": "alpha", "query": "operation:receipt-00"})
	op := selected["selected_operation"].(map[string]any)
	if op["work_id"] != w || op["origin_trace_available"] != true {
		t.Fatalf("lost operation origin: %#v", op)
	}
	for _, tc := range []struct {
		args map[string]any
		code string
	}{
		{map[string]any{"query": "operation:receipt-00"}, "node_required"},
		{map[string]any{"query": "job:job-any"}, "node_required"},
		{map[string]any{"query": "work:" + w, "node_id": "other"}, "node_mismatch"},
	} {
		res, out, err := invoke(s, "context", tc.args)
		if err != nil || !res.IsError || out["error"].(map[string]any)["code"] != tc.code {
			t.Fatalf("wrong refusal %#v %v", out, err)
		}
	}
}
