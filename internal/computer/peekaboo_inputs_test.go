package computer

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestPeekabooClickKindsAndInputStrategies(t *testing.T) {
	for _, kind := range []string{"double", "right", "middle", "triple", "long_press"} {
		t.Run(kind, func(t *testing.T) {
			args := map[string]any{"at": "100,120", kind: true, "foreground": true, "input_strategy": "synthOnly"}
			got, err := peekArgs("click", args)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(got, " ")
			for _, part := range []string{"--" + strings.ReplaceAll(kind, "_", "-"), "--foreground", "--input-strategy synthOnly", "--at 100,120"} {
				if !strings.Contains(text, part) {
					t.Fatal(got)
				}
			}
			if _, ok := args["snapshot"]; ok {
				t.Fatal("caller arguments mutated")
			}
		})
	}
	for _, tool := range []string{"click", "type", "key", "scroll", "move", "drag"} {
		for _, strategy := range []string{"actionFirst", "synthFirst", "actionOnly", "synthOnly"} {
			t.Run(tool+"/"+strategy, func(t *testing.T) {
				args := map[string]any{"input_strategy": strategy}
				if tool == "move" || tool == "drag" {
					args["foreground"] = true
				}
				got, err := peekArgs(tool, args)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(strings.Join(got, " "), "--input-strategy "+strategy) {
					t.Fatal(got)
				}
			})
		}
	}
	got, err := peekArgs("click", map[string]any{"at": "1,2", "middle": false, "triple": false, "long_press": false})
	if err != nil || !reflect.DeepEqual(got, []string{"click", "--at", "1,2"}) {
		t.Fatal("false flags changed default click", got, err)
	}
}

func TestPeekabooInputFlagsRefuseBeforeDispatch(t *testing.T) {
	cases := map[string]map[string]any{
		"long_background":          {"on": "B1", "long_press": true},
		"long_explicit_background": {"on": "B1", "long_press": true, "foreground": false},
		"unknown_strategy":         {"on": "B1", "input_strategy": "auto"},
		"wrong_strategy_case":      {"on": "B1", "input_strategy": "synthonly"},
		"strategy_type":            {"on": "B1", "input_strategy": true},
		"middle_type":              {"on": "B1", "middle": "true"},
		"triple_type":              {"on": "B1", "triple": 3},
		"long_type":                {"on": "B1", "long_press": 1.2},
	}
	kinds := []string{"double", "right", "middle", "triple", "long_press"}
	for i, a := range kinds {
		for _, b := range kinds[i+1:] {
			cases[a+"_"+b] = map[string]any{"on": "B1", a: true, b: true, "foreground": true}
		}
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			e, _, count, commands := peekFixture(t)
			o := peekObserve(t, e)
			in := peekAction(o, "invalid-input")
			in.Arguments = args
			before := len(*commands)
			if _, err := e.ActResult(context.Background(), in); err == nil {
				t.Fatal("invalid input accepted", args)
			}
			if *count != 0 || len(*commands) != before {
				t.Fatal("refused input reached backend")
			}
			if _, err := os.Stat(e.operationPath(in.OperationID)); !os.IsNotExist(err) {
				t.Fatal("invalid input consumed operation ID", err)
			}
		})
	}
	for _, tool := range []string{"see", "status", "screens"} {
		if _, err := peekArgs(tool, map[string]any{"input_strategy": "synthOnly"}); err == nil {
			t.Fatal("read-only operation accepts input override", tool)
		}
	}
}

func TestPeekabooNewInputCapabilitiesAreDiscoverable(t *testing.T) {
	e, _, _, commands := peekFixture(t)
	result, err := e.ObserveResult(context.Background(), ObserveInput{WorkID: "work_test", Tool: "help", Arguments: map[string]any{"tool": "click"}})
	if err != nil {
		t.Fatal(err)
	}
	spec := result["schema"].(peekSpec)
	for _, name := range []string{"middle", "triple", "long_press"} {
		if spec.Fields[name] != "bool" {
			t.Fatal(name, spec)
		}
	}
	if spec.Fields["input_strategy"] != "string" || spec.ReadOnly {
		t.Fatal(spec)
	}
	if !strings.Contains(spec.Note, "1.2s") || !strings.Contains(spec.Note, "synthOnly") {
		t.Fatal("missing native semantics", spec.Note)
	}
	if len(*commands) != 0 {
		t.Fatal("help invoked desktop")
	}
}

func TestPeekabooNewInputsRetainBindingAndExactlyOnce(t *testing.T) {
	for _, kind := range []string{"middle", "triple", "long_press"} {
		t.Run(kind, func(t *testing.T) {
			e, _, count, commands := peekFixture(t)
			o := peekObserve(t, e)
			in := peekAction(o, "new-input")
			in.Arguments = map[string]any{"at": "60,40", kind: true, "foreground": true, "input_strategy": "synthOnly"}
			result, err := e.ActResult(context.Background(), in)
			if err != nil || result["state"] != "backend_completed" {
				t.Fatal(result, err)
			}
			sent := strings.Join((*commands)[1], " ")
			for _, part := range []string{"--app dev.test", "--window-id 42", "--snapshot ps1_0123456789abcdef0123456789abcdef", "--bridge-socket /fixture/bridge.sock", "--input-strategy synthOnly"} {
				if !strings.Contains(sent, part) {
					t.Fatal(sent)
				}
			}
			if strings.Contains(sent, "--no-remote") {
				t.Fatal("backend switched")
			}
			result, err = e.ActResult(context.Background(), in)
			if err != nil || result["replayed"] != true || *count != 1 {
				t.Fatal("input replayed", result, err)
			}
			in.Arguments["input_strategy"] = "actionOnly"
			_, err = e.ActResult(context.Background(), in)
			code(t, err, "operation_conflict")
		})
	}
}

func TestPeekabooLongPressUnknownDoesNotFallbackOrRepeat(t *testing.T) {
	e, p, count, _ := peekFixture(t)
	o := peekObserve(t, e)
	old := p.run
	p.run = func(ctx context.Context, args []string, g *os.File, pause string) ([]byte, error) {
		if args[0] == "click" {
			*count++
			return nil, errors.New("lost receipt after dispatch")
		}
		return old(ctx, args, g, pause)
	}
	in := peekAction(o, "long-unknown")
	in.Arguments = map[string]any{"at": "60,40", "long_press": true, "foreground": true, "input_strategy": "synthOnly"}
	for i := 0; i < 2; i++ {
		r, err := e.ActResult(context.Background(), in)
		if err != nil || r["state"] != "unknown" {
			t.Fatal(r, err)
		}
	}
	if *count != 1 {
		t.Fatal("long press repeated", *count)
	}
}
