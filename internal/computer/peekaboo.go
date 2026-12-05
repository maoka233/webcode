package computer

// Peekaboo is a thin, explicit GUI-Bridge adapter. It delegates desktop work to
// the installed CLI, not to Peekaboo's model agent. No shell or fallback route.
import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type Peekaboo struct {
	CLI, Socket, Directory string
	// Test injection runs the same argument/response protocol, never native input.
	run func(context.Context, []string, *os.File, string) ([]byte, error)
}

type peekSpec struct {
	Command  []string          `json:"command"`
	ReadOnly bool              `json:"read_only"`
	Fields   map[string]string `json:"arguments"`
	Note     string            `json:"note"`
}

func fields(s string) map[string]string {
	out := map[string]string{}
	for _, f := range strings.Fields(s) {
		p := strings.SplitN(f, ":", 2)
		out[p[0]] = p[1]
	}
	return out
}
func peekSpecs() map[string]peekSpec {
	target := "app:string pid:int window_id:int window_title:string foreground:bool snapshot:string input_strategy:string"
	return map[string]peekSpec{
		"see":          {[]string{"see"}, true, fields("app:string pid:int window_id:int window_title:string mode:string screen_index:int no_elements:bool max_elements:int depth:int max_children:int"), "Screenshot plus bounded AX elements. No focus changes; no AI analysis or OCR. Use element IDs from data.ui_elements. Window IDs bind an exact target."},
		"apps":         {[]string{"app", "list"}, true, fields("include_hidden:bool include_background:bool"), "Running application inventory; no focus/input."},
		"windows":      {[]string{"window", "list"}, true, fields("app:string pid:int group_by_space:bool"), "Window IDs and titles for the selected application."},
		"screens":      {[]string{"screen", "list"}, true, fields(""), "Display inventory only."},
		"status":       {[]string{"permissions", "status"}, true, fields(""), "Permissions of the configured Peekaboo GUI Bridge, not the webcode host."},
		"click":        {[]string{"click"}, false, fields(target + " on:string at:string double:bool right:bool middle:bool triple:bool long_press:bool modifiers:string global:bool"), "Prefer on=opaque element ID from see. at uses logical coordinates, not resized preview pixels. Choose at most one of double/right/middle/triple/long_press. long_press holds 1.2s then releases and requires foreground=true; there is no persistent mouse-down/up. input_strategy: actionFirst, synthFirst, actionOnly, synthOnly. For deliberate physical input use foreground=true with synthOnly; no implicit foreground promotion or retry."},
		"type":         {[]string{"type"}, false, fields(target + " text:string clear:bool at:string coordinate_space:string delay:string accept_dispatched:bool"), "Literal text through Peekaboo. clear replaces a field. Unverified dispatch is not application success; observe the result before any retry."},
		"key":          {[]string{"press"}, false, fields(target + " key:string hold:string delay:string"), "Keyboard chord, e.g. cmd+a or Return. Exact snapshot for background; foreground=true for deliberate global keyboard input."},
		"scroll":       {[]string{"scroll"}, false, fields(target + " on:string direction:string amount:int smooth:bool"), "Scroll amount is Peekaboo ticks, NOT native-backend pixels. Prefer an element ID and fresh snapshot."},
		"move":         {[]string{"move"}, false, fields(target + " on:string at:string global:bool duration:string"), "Moves shared pointer; requires foreground=true."},
		"drag":         {[]string{"drag"}, false, fields(target + " from:string to:string duration:string steps:int button:string modifiers:string"), "Drag uses element IDs or global logical coordinates; requires foreground=true."},
		"focus_window": {[]string{"window", "focus"}, false, fields("app:string pid:int window_id:int window_title:string verify:bool"), "Activate the window in the current observation, then observe again. No automatic Space changes."},
		"menu_click":   {[]string{"menu", "click"}, false, fields("app:string pid:int window_id:int window_title:string foreground:bool path:string item:string"), "Invoke the selected application's menu item/path, not an approximate screen coordinate."},
	}
}

func NewPeekaboo(cli, socket, directory string) (*Peekaboo, error) {
	if !filepath.IsAbs(cli) || !filepath.IsAbs(socket) || !filepath.IsAbs(directory) {
		return nil, fault("peekaboo_not_configured", "configure absolute Peekaboo CLI, GUI bridge socket and state paths")
	}
	real, err := filepath.EvalSymlinks(cli)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(real)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return nil, fault("invalid_peekaboo", "CLI is not executable")
	}
	return &Peekaboo{CLI: real, Socket: socket, Directory: directory}, nil
}
func (p *Peekaboo) Help(tool string) (map[string]any, error) {
	specs := peekSpecs()
	if tool != "" {
		s, ok := specs[tool]
		if !ok {
			return nil, fault("unknown_desktop_tool", "unknown Peekaboo operation")
		}
		return map[string]any{"backend": "peekaboo", "tool": tool, "schema": s}, nil
	}
	return map[string]any{"backend": "peekaboo", "tools": specs, "display_preparation": "computer_act tool=prepare_desktop arguments.hold_seconds=300 (max900) before GUI work; release_desktop when done. computer_observe tool=display_status is read-only. help with arguments.tool returns each contract. This does not unlock macOS.", "routing": "computer_observe for read-only tools; computer_act for mutating tools. Use tool and arguments, never shell flags. Native coordinate actions require backend=native explicitly.", "custom_long_press": "For configurable 1..60000ms use computer_observe tool=help arguments.tool=long_press. Explicit native backend and a fresh native observation are required; this does not change Peekaboo or silently convert its coordinates.", "native_fallback": "explicit only; an error never switches backend or repeats input"}, nil
}
func peekArgs(tool string, args map[string]any) ([]string, error) {
	if err := validatePeekInput(tool, args); err != nil {
		return nil, err
	}
	spec, ok := peekSpecs()[tool]
	if !ok {
		return nil, fault("unknown_desktop_tool", "unsupported Peekaboo operation; use computer_observe tool=help")
	}
	out := append([]string{}, spec.Command...)
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		kind, ok := spec.Fields[k]
		if !ok {
			return nil, fault("invalid_desktop_argument", "argument not supported for "+tool+": "+k)
		}
		flag := "--" + strings.ReplaceAll(k, "_", "-")
		v := args[k]
		switch kind {
		case "bool":
			b, ok := v.(bool)
			if !ok {
				return nil, fault("invalid_desktop_argument", k+" must be boolean")
			}
			if b {
				out = append(out, flag)
			}
		case "string":
			s, ok := v.(string)
			if !ok || s == "" || !utf8.ValidString(s) || strings.ContainsRune(s, 0) || len(s) > MaxTextBytes {
				return nil, fault("invalid_desktop_argument", k+" must be bounded UTF-8 text")
			}
			if strings.HasPrefix(s, "--") {
				return nil, fault("invalid_desktop_argument", "option-like values are not accepted as CLI arguments")
			}
			if k == "mode" && s != "screen" && s != "window" && s != "frontmost" {
				return nil, fault("invalid_desktop_argument", "mode must be screen, window or frontmost")
			}
			if k == "direction" && s != "up" && s != "down" && s != "left" && s != "right" {
				return nil, fault("invalid_desktop_argument", "invalid scroll direction")
			}
			if k == "input_strategy" && s != "actionFirst" && s != "synthFirst" && s != "actionOnly" && s != "synthOnly" {
				return nil, fault("invalid_desktop_argument", "input_strategy must be actionFirst, synthFirst, actionOnly or synthOnly")
			}
			out = append(out, flag, s)
		case "int":
			b, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			f, err := strconv.ParseFloat(string(b), 64)
			if err != nil || !finite(f) || math.Trunc(f) != f || f < 0 || f > 1e9 {
				return nil, fault("invalid_desktop_argument", k+" must be a non-negative integer")
			}
			maximum := map[string]float64{"max_elements": 200, "depth": 20, "max_children": 100, "amount": 100, "steps": 100, "screen_index": 31}
			if limit, ok := maximum[k]; ok && (f > limit || (f == 0 && k != "screen_index")) {
				return nil, fault("invalid_desktop_argument", k+" exceeds bounded automation limits")
			}
			out = append(out, flag, strconv.FormatInt(int64(f), 10))
		}
	}
	if _, a := args["app"]; a {
		if _, b := args["pid"]; b {
			return nil, fault("invalid_target", "app and pid are mutually exclusive")
		}
	}
	if _, a := args["window_id"]; a {
		if _, b := args["window_title"]; b {
			return nil, fault("invalid_target", "choose one exact window selector")
		}
	}
	if tool == "click" {
		kinds := 0
		for _, kind := range []string{"double", "right", "middle", "triple", "long_press"} {
			if args[kind] == true {
				kinds++
			}
		}
		if kinds > 1 {
			return nil, fault("invalid_desktop_argument", "click accepts only one of double, right, middle, triple or long_press")
		}
		if args["long_press"] == true && args["foreground"] != true {
			return nil, fault("foreground_required", "long_press moves the physical pointer and requires foreground=true; it holds for 1.2s then releases")
		}
	}
	if tool == "move" || tool == "drag" {
		if args["foreground"] != true {
			return nil, fault("foreground_required", "this operation moves the physical pointer; set foreground=true explicitly")
		}
	}
	return out, nil
}
func (p *Peekaboo) process(ctx context.Context, args []string, gate *os.File, pause string) ([]byte, error) {
	st, err := os.Stat(p.Socket)
	if err != nil || st.Mode()&os.ModeSocket == 0 {
		return nil, fault("peekaboo_bridge_unavailable", "open the configured Peekaboo GUI app in the logged-in desktop; no alternate host will be used")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.CLI, args...)
	configureCancellation(cmd)
	if gate != nil {
		inheritGate(cmd, gate)
	}
	stdout := &cappedOutput{limit: 512 << 10}
	stderr := &cappedOutput{limit: 4096}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	done := make(chan struct{})
	watch := make(chan struct{})
	if pause != "" {
		go func() {
			defer close(watch)
			t := time.NewTicker(25 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-ctx.Done():
					return
				case <-t.C:
					if _, e := os.Stat(pause); e == nil || !os.IsNotExist(e) {
						cancel()
						return
					}
				}
			}
		}()
	} else {
		close(watch)
	}
	err = cmd.Run()
	close(done)
	<-watch
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdout.overflow {
		return nil, fault("peekaboo_output_too_large", "bounded CLI response exceeded 512 KiB")
	}
	// A nonzero CLI status can still have a useful structured failure/partial result.
	if stdout.Len() == 0 {
		if err != nil {
			return nil, fault("peekaboo_process_failed", "Peekaboo exited without a structured result; input outcome may be unknown")
		}
		return nil, fault("peekaboo_invalid_result", "Peekaboo emitted no JSON")
	}
	if err != nil {
		var status struct {
			Success *bool `json:"success"`
		}
		if json.Unmarshal(stdout.Bytes(), &status) != nil || status.Success == nil || *status.Success {
			return nil, fault("peekaboo_process_failed", "nonzero CLI exit was not an explicit structured failure; outcome may be unknown")
		}
	}
	return stdout.Bytes(), nil
}
func (p *Peekaboo) Call(ctx context.Context, tool string, args map[string]any, gate *os.File, pause string) (map[string]any, error) {
	argv, err := peekArgs(tool, args)
	if err != nil {
		return nil, err
	}
	var capture string
	if tool == "see" {
		if err = os.MkdirAll(p.Directory, 0700); err != nil {
			return nil, err
		}
		dir, err := os.MkdirTemp(p.Directory, "capture-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		capture = filepath.Join(dir, "frame.png")
		argv = append(argv, "--path", capture)
		if _, ok := args["max_elements"]; !ok {
			argv = append(argv, "--max-elements", "60")
		}
		if _, ok := args["depth"]; !ok {
			argv = append(argv, "--depth", "12")
		}
		if _, ok := args["max_children"]; !ok {
			argv = append(argv, "--max-children", "60")
		}
		argv = append(argv, "--timeout", "15s")
	}
	argv = append(argv, "--bridge-socket", p.Socket, "--json")
	run := p.run
	if run == nil {
		run = p.process
	}
	b, err := run(ctx, argv, gate, pause)
	if err != nil {
		return nil, err
	}
	var data map[string]any
	decoder := json.NewDecoder(bytes.NewReader(b))
	if err = decoder.Decode(&data); err != nil || data == nil {
		return nil, fault("peekaboo_invalid_result", "CLI did not return a JSON object")
	}
	var more any
	if decoder.Decode(&more) != io.EOF {
		return nil, fault("peekaboo_invalid_result", "multiple CLI responses")
	}
	if _, ok := data["success"].(bool); !ok {
		return nil, fault("peekaboo_invalid_result", "missing explicit success/failure flag")
	}
	delete(data, "debug_logs")
	result := map[string]any{"backend": "peekaboo", "tool": tool, "backend_result": data}
	// Never publish a failed observation as if it were successful.
	if tool == "see" && data["success"] == true {
		imageBytes, w, h, ow, oh, err := boundedPeekImage(capture)
		if err != nil {
			return nil, err
		}
		result["_image"] = imageBytes
		result["mime_type"] = "image/jpeg"
		result["image"] = map[string]any{"width": w, "height": h, "source_width": ow, "source_height": oh, "coordinates": "Preview pixels may be scaled. Prefer AX element IDs. For coordinate input use Peekaboo coordinate_context.logical_bounds and original source dimensions; CLI at is logical, not preview pixels."}
	}
	return result, nil
}
func boundedPeekImage(path string) ([]byte, int, int, int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, 0, 0, 0, fault("peekaboo_missing_image", "Peekaboo reported success without the requested screenshot")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 32<<20 {
		return nil, 0, 0, 0, 0, fault("peekaboo_invalid_image", "screenshot exceeds file bounds")
	}
	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || int64(cfg.Width)*int64(cfg.Height) > 32_000_000 {
		return nil, 0, 0, 0, 0, fault("peekaboo_invalid_image", "invalid screenshot dimensions")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, 0, 0, 0, 0, err
	}
	src, _, err := image.Decode(f)
	if err != nil {
		return nil, 0, 0, 0, 0, err
	}
	scale := math.Min(1, math.Min(1280/float64(cfg.Width), 3200/float64(cfg.Height)))
	w := max(1, int(float64(cfg.Width)*scale))
	h := max(1, int(float64(cfg.Height)*scale))
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dst.Set(x, y, src.At(src.Bounds().Min.X+x*cfg.Width/w, src.Bounds().Min.Y+y*cfg.Height/h))
		}
	}
	for _, quality := range []int{85, 70, 50} {
		var b bytes.Buffer
		if err = jpeg.Encode(&b, dst, &jpeg.Options{Quality: quality}); err != nil {
			return nil, 0, 0, 0, 0, err
		}
		if b.Len() <= MaxImageBytes {
			return b.Bytes(), w, h, cfg.Width, cfg.Height, nil
		}
	}
	return nil, 0, 0, 0, 0, fmt.Errorf("screenshot cannot fit within %d bytes", MaxImageBytes)
}
