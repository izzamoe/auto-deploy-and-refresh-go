package mcp

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/izzamoe/auto-deploy/internal/ops"
)

// MaxResponseBytes is the most one tool answer may carry (contracts/mcp-tools.md §2, FR-040,
// NFR-012): an agent's context is not a place to dump a journal. Each copy of the answer (the
// structured content and its text twin) stays within it.
const MaxResponseBytes = 80 * 1024

// capMargin leaves room for the "truncated" and "hint" fields added to a cut answer.
const capMargin = 512

const truncatedHint = "The answer was cut to fit 80 KiB. Narrow the request (a smaller lines or limit, since/until, grep, or one app) or follow nextCursor when it is present."

// ok builds a successful tool result: the structured content of the tool's output schema and a JSON
// copy of it in the text content (contracts/mcp-tools.md §2). The value is round-tripped through JSON
// so structuredContent is always the plain objects a client sees. Text that came from an app or a
// third party (every untrusted* field, and the params an agent or a log supplied) has its control
// characters removed here, and an answer over MaxResponseBytes is cut with truncated:true and a
// hint rather than sent whole.
func ok(v any) CallResult {
	raw, err := json.Marshal(v)
	if err != nil {
		return toolError("internal_error", "The answer could not be encoded", "", true)
	}
	var plain any
	if err := json.Unmarshal(raw, &plain); err != nil {
		return toolError("internal_error", "The answer could not be encoded", "", true)
	}
	plain = cleanUntrusted(plain, false)
	if raw, err = json.Marshal(plain); err != nil {
		return toolError("internal_error", "The answer could not be encoded", "", true)
	}
	if len(raw) > MaxResponseBytes {
		obj, isObj := plain.(map[string]any)
		if !isObj {
			return toolError("internal_error", "The answer is too large to send", "Narrow the request", false)
		}
		if raw, err = shrinkToCap(obj); err != nil {
			return toolError("internal_error", "The answer could not be encoded", "", true)
		}
		plain = obj
	}
	return CallResult{Content: []Content{{Type: "text", Text: string(raw)}}, StructuredContent: plain}
}

// cleanUntrusted strips control and format characters from every string under an untrusted* key or
// a params key; other strings are the server's own and stay as they are.
func cleanUntrusted(v any, inside bool) any {
	switch x := v.(type) {
	case string:
		if inside {
			return ops.CleanUntrusted(x, 1<<30)
		}
	case []any:
		for i, e := range x {
			x[i] = cleanUntrusted(e, inside)
		}
	case map[string]any:
		for k, e := range x {
			x[k] = cleanUntrusted(e, inside || k == "params" || strings.HasPrefix(k, "untrusted"))
		}
	}
	return v
}

// shrinkToCap cuts the biggest list (halving it, newest-first lists keep their head) and, when no
// list is left, the biggest string, until the answer fits, then marks it truncated.
func shrinkToCap(obj map[string]any) ([]byte, error) {
	obj["truncated"] = true
	if _, has := obj["hint"]; !has {
		obj["hint"] = truncatedHint
	}
	for range 64 {
		raw, err := json.Marshal(obj)
		if err != nil || len(raw)+capMargin <= MaxResponseBytes {
			return raw, err
		}
		key, size := "", 0
		isList := false
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b, _ := json.Marshal(obj[k])
			switch obj[k].(type) {
			case []any:
				if len(b) > size || (!isList && len(b) >= size) {
					key, size, isList = k, len(b), true
				}
			case string:
				if !isList && len(b) > size {
					key, size = k, len(b)
				}
			}
		}
		if key == "" {
			break
		}
		switch x := obj[key].(type) {
		case []any:
			obj[key] = x[:len(x)/2]
		case string:
			r := []rune(x)
			obj[key] = string(r[:len(r)/2])
		}
	}
	obj["hint"] = truncatedHint
	return json.Marshal(obj)
}
