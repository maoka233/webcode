package computer

import (
	"bytes"
	"strings"
	"testing"
)

func TestStrictJSON(t *testing.T) {
	for _, s := range []string{`{"work_id":"work_a","hidden":true}`, `{"work_id":"work_a"} {}`, `{"work_id":"work_a"} junk`, strings.Repeat("x", 65537), string([]byte{255})} {
		var in ObserveInput
		if err := DecodeStrict(strings.NewReader(s), &in); err == nil {
			t.Fatalf("accepted %q", s[:min(len(s), 40)])
		}
	}
	var in ObserveInput
	if err := DecodeStrict(strings.NewReader(`{"work_id":"work_a"}`), &in); err != nil {
		t.Fatal(err)
	}
}
func TestValidActionFamilies(t *testing.T) {
	for _, a := range []Action{
		{Type: "click", X: f64(0), Y: f64(0), Button: "right", ClickCount: 2, Modifiers: []string{"shift"}},
		{Type: "move", X: f64(0), Y: f64(0)},
		{Type: "drag", X: f64(0), Y: f64(0), ToX: f64(10), ToY: f64(10), DurationMS: 200},
		{Type: "type", Text: "中文 English 😀"},
		{Type: "key", Key: "a", Modifiers: []string{"command", "shift"}},
		{Type: "scroll", X: f64(0), Y: f64(0), DeltaX: 12, DeltaY: -300},
		{Type: "wait", WaitMS: 500},
	} {
		t.Run(a.Type, func(t *testing.T) {
			if err := validateActions([]Action{a}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestInvalidActionArguments(t *testing.T) {
	cases := []Action{
		{Type: "click"}, {Type: "click", X: f64(0), Y: f64(0), Button: "middle"}, {Type: "click", X: f64(0), Y: f64(0), ClickCount: 3},
		{Type: "type", Text: ""}, {Type: "type", Text: "a\x00b"}, {Type: "type", Text: strings.Repeat("a", 8193)},
		{Type: "key", Key: "enter", Modifiers: []string{"meta"}}, {Type: "key", Key: "a", Modifiers: []string{"command", "command"}},
		{Type: "key", Key: "a", X: f64(1)}, {Type: "key", Key: "bad"}, {Type: "wait", WaitMS: 2001},
		{Type: "wait", WaitMS: 1, Text: "extra"}, {Type: "move", X: f64(0), Y: f64(0), ToX: f64(1)},
		{Type: "drag", X: f64(0), Y: f64(0), ToX: f64(1), ToY: f64(1), DurationMS: -1},
		{Type: "scroll", X: f64(0), Y: f64(0)}, {Type: "scroll", X: f64(0), Y: f64(0), DeltaY: 4097},
	}
	for i, a := range cases {
		if err := validateActions([]Action{a}); err == nil {
			t.Fatalf("case %d accepted %+v", i, a)
		}
	}
}
func TestBatchBudgets(t *testing.T) {
	if err := validateActions(nil); err == nil {
		t.Fatal("empty")
	}
	a := make([]Action, 11)
	for i := range a {
		a[i] = Action{Type: "wait", WaitMS: 1}
	}
	if err := validateActions(a); err == nil {
		t.Fatal("count")
	}
	if err := validateActions([]Action{{Type: "wait", WaitMS: 2000}, {Type: "wait", WaitMS: 2000}, {Type: "wait", WaitMS: 2000}}); err == nil {
		t.Fatal("duration")
	}
}
func TestFrameValidation(t *testing.T) {
	_, d := fixture(t)
	for _, what := range []string{"empty", "size", "mime", "dims", "corrupt", "permission"} {
		t.Run(what, func(t *testing.T) {
			f := d.frame
			switch what {
			case "empty":
				f.Image = nil
			case "size":
				f.Image = bytes.Repeat([]byte{0}, MaxImageBytes+1)
			case "mime":
				f.MIME = "image/jpeg"
			case "dims":
				f.Width++
			case "corrupt":
				f.Image = []byte("not PNG")
			case "permission":
				f.Desktop.ScreenAllowed = false
			}
			if err := validateFrame(f); err == nil {
				t.Fatal("accepted bad frame")
			}
		})
	}
}
func TestNativeUnsupportedOnLinux(t *testing.T) {
	if testing.Short() {
		t.Skip("constructor platform check")
	}
	_, err := NewNativeDriver("/nonexistent")
	if err == nil {
		t.Fatal("invalid native helper accepted")
	}
}
