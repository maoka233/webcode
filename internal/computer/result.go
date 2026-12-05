package computer

import "encoding/json"

// Image bytes use the existing MCP transport convention, never JSON journals.
func ObserveMap(o *Observation) map[string]any {
	out := object(o)
	if o != nil && len(o.Frame.Image) > 0 {
		out["_image"] = o.Frame.Image
		out["mime_type"] = o.Frame.MIME
	}
	return out
}
func ResultMap(r Result) map[string]any {
	out := object(r)
	if r.Observation != nil && len(r.Observation.Frame.Image) > 0 {
		out["_image"] = r.Observation.Frame.Image
		out["mime_type"] = r.Observation.Frame.MIME
	}
	return out
}
func object(v any) map[string]any {
	b, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		out = map[string]any{}
	}
	return out
}
