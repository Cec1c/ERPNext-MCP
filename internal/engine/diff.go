package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/Cec1c/ERPNext-MCP/internal/requests"
)

// ChildOp describes one safe row-level mutation on a Frappe child table.
type ChildOp struct {
	Table string         `json:"table"`
	Op    string         `json:"op"` // "append" | "update_by_name" | "delete_by_name"
	Name  string         `json:"name,omitempty"`
	Row   map[string]any `json:"row,omitempty"`
}

// ApplyChildOps applies row-level append/update_by_name/delete_by_name operations against
// currentDoc's existing child tables without risking silent deletion of untouched rows.
func ApplyChildOps(currentDoc map[string]any, ops []ChildOp) (map[string][]any, []map[string]any, error) {
	if len(ops) == 0 {
		return nil, nil, nil
	}
	tables := make(map[string][]any)
	summaries := make([]map[string]any, 0, len(ops))

	getTable := func(tableField string) ([]any, error) {
		if rows, ok := tables[tableField]; ok {
			return rows, nil
		}
		raw, exists := currentDoc[tableField]
		if !exists || raw == nil {
			tables[tableField] = []any{}
			return tables[tableField], nil
		}
		arr, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("field %q on current document is not a child table array", tableField)
		}
		cloned := make([]any, len(arr))
		for i, item := range arr {
			cloned[i] = deepCloneAny(item)
		}
		tables[tableField] = cloned
		return cloned, nil
	}

	for i, op := range ops {
		tbl := strings.TrimSpace(op.Table)
		if tbl == "" {
			return nil, nil, fmt.Errorf("child_ops[%d]: table fieldname is required", i)
		}
		rows, err := getTable(tbl)
		if err != nil {
			return nil, nil, err
		}

		switch strings.ToLower(strings.TrimSpace(op.Op)) {
		case "append":
			if len(op.Row) == 0 {
				return nil, nil, fmt.Errorf("child_ops[%d]: append requires non-empty row object", i)
			}
			newRow := deepCloneMap(op.Row)
			rows = append(rows, newRow)
			tables[tbl] = rows
			summaries = append(summaries, map[string]any{
				"table": tbl,
				"op":    "append",
				"index": len(rows) - 1,
			})

		case "update_by_name":
			if strings.TrimSpace(op.Name) == "" {
				return nil, nil, fmt.Errorf("child_ops[%d]: update_by_name requires row name", i)
			}
			if len(op.Row) == 0 {
				return nil, nil, fmt.Errorf("child_ops[%d]: update_by_name requires non-empty row patch", i)
			}
			found := false
			for idx, item := range rows {
				rm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if fmt.Sprintf("%v", rm["name"]) == op.Name {
					for k, v := range op.Row {
						if k == "name" && fmt.Sprintf("%v", v) != op.Name {
							return nil, nil, fmt.Errorf("child_ops[%d]: cannot rename row %q inside update_by_name", i, op.Name)
						}
						rm[k] = deepCloneAny(v)
					}
					rows[idx] = rm
					found = true
					break
				}
			}
			if !found {
				return nil, nil, fmt.Errorf("child_ops[%d]: child row %q not found in table %q", i, op.Name, tbl)
			}
			tables[tbl] = rows
			summaries = append(summaries, map[string]any{
				"table": tbl,
				"op":    "update_by_name",
				"name":  op.Name,
			})

		case "delete_by_name":
			if strings.TrimSpace(op.Name) == "" {
				return nil, nil, fmt.Errorf("child_ops[%d]: delete_by_name requires row name", i)
			}
			found := false
			filtered := make([]any, 0, len(rows))
			for _, item := range rows {
				if rm, ok := item.(map[string]any); ok && fmt.Sprintf("%v", rm["name"]) == op.Name {
					found = true
					continue
				}
				filtered = append(filtered, item)
			}
			if !found {
				return nil, nil, fmt.Errorf("child_ops[%d]: child row %q not found in table %q", i, op.Name, tbl)
			}
			tables[tbl] = filtered
			summaries = append(summaries, map[string]any{
				"table": tbl,
				"op":    "delete_by_name",
				"name":  op.Name,
			})

		default:
			return nil, nil, fmt.Errorf("child_ops[%d]: unsupported op %q (use 'append', 'update_by_name', or 'delete_by_name')", i, op.Op)
		}
	}

	return tables, summaries, nil
}

// ComputeFieldDiff computes field-level old -> new scalar diffs and child table row delta summaries.
func ComputeFieldDiff(currentDoc, patchDoc map[string]any) (map[string]any, map[string]any) {
	scalarDiff := make(map[string]any)
	childSummary := make(map[string]any)
	if patchDoc == nil {
		return scalarDiff, childSummary
	}

	for k, newVal := range patchDoc {
		if k == "modified" {
			continue
		}
		oldVal := currentDoc[k]
		if newRows, isList := newVal.([]any); isList {
			oldRows, _ := oldVal.([]any)
			childSummary[k] = summarizeChildTableDiff(oldRows, newRows)
			continue
		}
		if !jsonEqual(oldVal, newVal) {
			scalarDiff[k] = map[string]any{
				"old": oldVal,
				"new": newVal,
			}
		}
	}
	return scalarDiff, childSummary
}

func summarizeChildTableDiff(before, after []any) map[string]any {
	oldByName := make(map[string]map[string]any)
	for _, r := range before {
		if m, ok := r.(map[string]any); ok {
			if name, ok := m["name"].(string); ok && name != "" {
				oldByName[name] = m
			}
		}
	}
	newByName := make(map[string]map[string]any)
	added := 0
	updated := 0
	for _, r := range after {
		m, ok := r.(map[string]any)
		if !ok {
			added++
			continue
		}
		name, _ := m["name"].(string)
		if name == "" {
			added++
			continue
		}
		newByName[name] = m
		oldRow, existed := oldByName[name]
		if !existed {
			added++
			continue
		}
		if rowChanged(oldRow, m) {
			updated++
		}
	}
	removed := 0
	for name := range oldByName {
		if _, kept := newByName[name]; !kept {
			removed++
		}
	}
	return map[string]any{
		"before":  len(before),
		"after":   len(after),
		"added":   added,
		"updated": updated,
		"removed": removed,
	}
}

func rowChanged(oldRow, newRow map[string]any) bool {
	for k, nv := range newRow {
		if k == "idx" || k == "modified" || k == "modified_by" || k == "creation" {
			continue
		}
		if !jsonEqual(oldRow[k], nv) {
			return true
		}
	}
	return false
}

func jsonEqual(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	ab, err1 := requests.Canonical(a)
	bb, err2 := requests.Canonical(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return string(ab) == string(bb)
}

func deepCloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		cp := make(map[string]any, len(m))
		for k, v := range m {
			cp[k] = v
		}
		return cp
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func deepCloneAny(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

// ValidateChildOps validates a slice of ChildOp before fetching anything.
func ValidateChildOps(ops []ChildOp) error {
	for i, op := range ops {
		if strings.TrimSpace(op.Table) == "" {
			return fmt.Errorf("child_ops[%d]: table is required", i)
		}
		switch strings.ToLower(strings.TrimSpace(op.Op)) {
		case "append":
			if len(op.Row) == 0 {
				return fmt.Errorf("child_ops[%d]: append requires row", i)
			}
		case "update_by_name":
			if strings.TrimSpace(op.Name) == "" || len(op.Row) == 0 {
				return fmt.Errorf("child_ops[%d]: update_by_name requires name and row", i)
			}
		case "delete_by_name":
			if strings.TrimSpace(op.Name) == "" {
				return fmt.Errorf("child_ops[%d]: delete_by_name requires name", i)
			}
		default:
			return errors.New("child_ops[].op must be 'append', 'update_by_name', or 'delete_by_name'")
		}
	}
	return nil
}
