package engine

import (
	"encoding/json"
	"fmt"
	"strings"
)

func compactJSON(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func toolResultText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var parts []string
		for _, p := range t {
			if m, ok := p.(map[string]any); ok {
				parts = append(parts, Str(m, "text"))
			}
		}
		return strings.Join(parts, " ")
	default:
		return compactJSON(v)
	}
}

func fmtNum(f *float64) string {
	if f == nil {
		return "-"
	}
	return fmt.Sprintf("%g", *f)
}
