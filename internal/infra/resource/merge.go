package resource

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Merge applies a change to a spec the way a JSON merge patch (RFC 7386)
// does: a field the change names replaces the old value (a map is merged
// key by key), null removes it, and a field it leaves out keeps its value.
// So `capi infra deployment edit api --replicas 5` and a file without replicas:
// never undo each other.
func Merge(base, change map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(change))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range change {
		if v == nil {
			delete(out, k)
			continue
		}
		if cm, ok := v.(map[string]any); ok {
			if bm, ok := out[k].(map[string]any); ok {
				out[k] = Merge(bm, cm)
				continue
			}
			out[k] = Merge(nil, cm)
			continue
		}
		out[k] = v
	}
	return out
}

// Change is one field that differs.
type Change struct {
	Field  string `json:"field"`
	Before any    `json:"before,omitempty"`
	After  any    `json:"after,omitempty"`
}

// Diff lists what differs between two specs, field by field (maps key by
// key: env.LOG_LEVEL), in order.
func Diff(before, after map[string]any) []Change {
	var out []Change
	diff("", before, after, &out)
	sort.Slice(out, func(i, j int) bool { return out[i].Field < out[j].Field })
	return out
}

func diff(prefix string, a, b map[string]any, out *[]Change) {
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	for k := range keys {
		av, aok := a[k]
		bv, bok := b[k]
		name := prefix + k
		am, aIsMap := av.(map[string]any)
		bm, bIsMap := bv.(map[string]any)
		if aIsMap && bIsMap {
			diff(name+".", am, bm, out)
			continue
		}
		if aok && bok && same(av, bv) {
			continue
		}
		if !aok && empty(bv) || !bok && empty(av) {
			continue
		}
		c := Change{Field: name}
		if aok {
			c.Before = plain(av)
		}
		if bok {
			c.After = plain(bv)
		}
		*out = append(*out, c)
	}
}

// same compares two values after a round trip through JSON, so 3 and
// json.Number("3") are the same.
func same(a, b any) bool {
	return reflect.DeepEqual(canon(a), canon(b))
}

func canon(v any) any {
	bs, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(bs, &out)
	return out
}

func empty(v any) bool {
	switch t := canon(v).(type) {
	case nil:
		return true
	case string:
		return t == ""
	case bool:
		return !t
	case float64:
		return t == 0
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	}
	return false
}

// FormatChanges writes changes as lines: "~ replicas: 3 -> 5".
func FormatChanges(changes []Change) string {
	var b strings.Builder
	for _, c := range changes {
		switch {
		case c.Before == nil:
			fmt.Fprintf(&b, "+ %s: %s\n", c.Field, short(c.After))
		case c.After == nil:
			fmt.Fprintf(&b, "- %s: %s\n", c.Field, short(c.Before))
		default:
			fmt.Fprintf(&b, "~ %s: %s -> %s\n", c.Field, short(c.Before), short(c.After))
		}
	}
	return b.String()
}

func short(v any) string {
	b, _ := json.Marshal(v)
	s := string(b)
	if len(s) > 80 {
		s = s[:77] + "..."
	}
	return s
}
