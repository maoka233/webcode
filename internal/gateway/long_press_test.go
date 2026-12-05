package gateway

import (
	"testing"
	"time"
	"webcode/internal/computer"
)

func TestOnlyExplicitValidNativeHoldExtendsGatewayBudget(t *testing.T) {
	g := &Gateway{timeout: 20 * time.Second}
	ms := 22000
	x := 100.0
	in := computer.ActInput{Backend: "native", Actions: []computer.Action{{Type: "long_press", X: &x, Y: &x, HoldMS: &ms}}}
	if got := g.invocationTimeout("computer_act", in); got != 42*time.Second {
		t.Fatal(got)
	}
	for _, name := range []string{"context", "exec", "computer_observe", "read"} {
		if g.invocationTimeout(name, in) != g.timeout {
			t.Fatal("unrelated call extended", name)
		}
	}
	mutations := []func(*computer.ActInput){func(i *computer.ActInput) { i.Backend = "peekaboo" }, func(i *computer.ActInput) { i.Tool = "click" }, func(i *computer.ActInput) { i.Arguments = map[string]any{"anything": true} }, func(i *computer.ActInput) { i.Mode = "release" }, func(i *computer.ActInput) { i.Actions = append(i.Actions, i.Actions[0]) }, func(i *computer.ActInput) { bad := 60001; i.Actions[0].HoldMS = &bad }}
	for _, m := range mutations {
		c := in
		c.Actions = append([]computer.Action{}, in.Actions...)
		m(&c)
		if g.invocationTimeout("computer_act", c) != g.timeout {
			t.Fatal("invalid call extended", c)
		}
	}
	obj := map[string]any{"backend": "native", "actions": []any{map[string]any{"type": "long_press", "x": 10, "y": 10, "hold_ms": 5000}}}
	if g.invocationTimeout("computer_act", obj) != 25*time.Second {
		t.Fatal("forwarded JSON shape loses hold budget")
	}
	for _, bad := range []any{nil, map[string]any{"backend": "native", "actions": []any{map[string]any{"type": "long_press", "x": 1, "y": 1, "hold_ms": 2.5}}}, make(chan bool)} {
		if g.invocationTimeout("computer_act", bad) != g.timeout {
			t.Fatal("invalid JSON grants extra budget")
		}
	}
}
