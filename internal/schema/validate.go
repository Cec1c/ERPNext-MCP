package schema

import (
	"context"
	"fmt"
	"strings"

	"github.com/Cec1c/ERPNext-MCP/internal/frappe"
)

// ValidateDocPayload performs lightweight structural, select-option, and link-existence preflight
// using the merged non-admin DocType schema (never trying to simulate Frappe server hooks).
func ValidateDocPayload(ctx context.Context, client *frappe.Client, cache *Cache, doctype string, doc map[string]any) (map[string]any, error) {
	existsCache := make(map[string]bool)
	localSchemas := make(map[string]map[string]any)

	validation := map[string]any{
		"valid":                   true,
		"missing_required_fields": []string{},
		"invalid_select_values":   []map[string]any{},
		"unknown_link_values":     []map[string]any{},
		"invalid_child_tables":    []map[string]any{},
		"warnings":                []string{},
	}

	if err := validateInto(ctx, client, cache, doctype, doc, "", validation, localSchemas, existsCache); err != nil {
		return nil, err
	}

	missing := validation["missing_required_fields"].([]string)
	badSel := validation["invalid_select_values"].([]map[string]any)
	badLinks := validation["unknown_link_values"].([]map[string]any)
	badTables := validation["invalid_child_tables"].([]map[string]any)
	validation["valid"] = len(missing) == 0 && len(badSel) == 0 && len(badLinks) == 0 && len(badTables) == 0
	return validation, nil
}

func validateInto(
	ctx context.Context,
	client *frappe.Client,
	cache *Cache,
	doctype string,
	doc map[string]any,
	prefix string,
	validation map[string]any,
	localSchemas map[string]map[string]any,
	existsCache map[string]bool,
) error {
	sc, ok := localSchemas[doctype]
	if !ok {
		var err error
		sc, err = LoadDocTypeSchema(ctx, client, cache, doctype)
		if err != nil {
			return err
		}
		localSchemas[doctype] = sc
	}

	fields, _ := sc["fields"].([]map[string]any)
	fieldByName := make(map[string]map[string]any, len(fields))
	for _, f := range fields {
		fn := strVal(f["fieldname"])
		if fn != "" {
			fieldByName[fn] = f
		}
	}

	for _, f := range fields {
		fn := strVal(f["fieldname"])
		ft := strVal(f["fieldtype"])
		path := joinPath(prefix, fn)
		val, present := doc[fn]

		if boolVal(f["reqd"]) && !boolVal(f["read_only"]) && strVal(f["mandatory_depends_on"]) == "" && f["default"] == nil {
			if (!present || isEmptyValue(val)) && ft != "Section Break" && ft != "Column Break" && ft != "Tab Break" {
				// Don't flag naming_series or autoname fields when server generates them.
				if fn != "naming_series" {
					missing := validation["missing_required_fields"].([]string)
					validation["missing_required_fields"] = append(missing, path)
				}
			}
		}

		if !present || isEmptyValue(val) {
			continue
		}

		switch ft {
		case "Select":
			if opts, ok := f["select_options"].([]string); ok && len(opts) > 0 {
				sval := strVal(val)
				matched := false
				for _, opt := range opts {
					if opt == sval {
						matched = true
						break
					}
				}
				if !matched {
					badSel := validation["invalid_select_values"].([]map[string]any)
					validation["invalid_select_values"] = append(badSel, map[string]any{
						"path":    path,
						"value":   sval,
						"options": opts,
					})
				}
			}

		case "Link":
			targetDT := strVal(f["options"])
			if targetDT != "" {
				sval, isStr := val.(string)
				if !isStr {
					badLinks := validation["unknown_link_values"].([]map[string]any)
					validation["unknown_link_values"] = append(badLinks, map[string]any{
						"path":           path,
						"target_doctype": targetDT,
						"value":          val,
						"message":        "Link value must be a string document name.",
					})
					continue
				}
				key := targetDT + "\x00" + sval
				exists, seen := existsCache[key]
				if !seen {
					okExist, err := client.DocExists(ctx, targetDT, sval)
					if err != nil {
						// Non-admin user may lack direct read on linked master; record warning rather than false error.
						warns := validation["warnings"].([]string)
						validation["warnings"] = append(warns, fmt.Sprintf("Could not verify Link %s=%q (%s): %v", path, sval, targetDT, err))
						existsCache[key] = true
						continue
					}
					exists = okExist
					existsCache[key] = exists
				}
				if !exists {
					badLinks := validation["unknown_link_values"].([]map[string]any)
					validation["unknown_link_values"] = append(badLinks, map[string]any{
						"path":           path,
						"fieldname":      fn,
						"target_doctype": targetDT,
						"value":          sval,
					})
				}
			}

		case "Table", "Table MultiSelect":
			childDT := strVal(f["options"])
			rows, isList := val.([]any)
			if !isList {
				badTables := validation["invalid_child_tables"].([]map[string]any)
				validation["invalid_child_tables"] = append(badTables, map[string]any{
					"path":          path,
					"child_doctype": childDT,
					"message":       "Expected a JSON array of child rows.",
				})
				continue
			}
			for i, row := range rows {
				rowPath := fmt.Sprintf("%s[%d]", path, i)
				rowMap, ok := row.(map[string]any)
				if !ok {
					badTables := validation["invalid_child_tables"].([]map[string]any)
					validation["invalid_child_tables"] = append(badTables, map[string]any{
						"path":          rowPath,
						"child_doctype": childDT,
						"message":       "Expected each child row to be a JSON object.",
					})
					continue
				}
				if childDT != "" {
					if err := validateInto(ctx, client, cache, childDT, rowMap, rowPath, validation, localSchemas, existsCache); err != nil {
						// Child schema failure is non-fatal warning.
						warns := validation["warnings"].([]string)
						validation["warnings"] = append(warns, fmt.Sprintf("Child schema unavailable for %s: %v", childDT, err))
					}
				}
			}
		}
	}
	return nil
}

func joinPath(prefix, field string) string {
	if prefix == "" {
		return field
	}
	return prefix + "." + field
}

func isEmptyValue(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}
