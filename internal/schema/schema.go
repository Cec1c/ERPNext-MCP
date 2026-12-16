package schema

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/frappe"
)

var layoutFieldTypes = map[string]struct{}{
	"Section Break": {},
	"Column Break":  {},
	"Tab Break":     {},
}

// LoadDocTypeSchema loads a deduplicated, bilingual, permission-aware schema for doctype.
// Primary path: Frappe native `frappe.desk.form.load.getdoctype` (non-System-Manager safe,
// merges Custom Field + Property Setter, includes __messages translations and permissions).
// Fallback paths: /api/v2/doctype/{dt}/meta, then legacy /api/resource/DocType + Custom Field + Property Setter.
func LoadDocTypeSchema(ctx context.Context, client *frappe.Client, cache *Cache, doctype string) (map[string]any, error) {
	settings := client.Settings()
	if cache != nil {
		if cached := cache.Get(settings, doctype); cached != nil {
			return cached, nil
		}
	}

	// Fetch current user roles once (best effort, never fails schema load).
	userRoles := loadUserRolesBestEffort(ctx, client, cache)

	// 1. Primary non-admin-safe Frappe native getdoctype endpoint.
	if payload, err := client.GetDocTypeViaLoad(ctx, doctype); err == nil {
		if built := buildFromGetDocType(payload, doctype, userRoles, settings, cache); built != nil {
			if cache != nil {
				cache.Put(settings, doctype, built)
			}
			return built, nil
		}
	} else {
		// If getdoctype explicitly returned 403/404 for a missing/denied business DocType,
		// check whether fallback makes sense (only fallback on 404/405/501 method unavailability
		// or older Frappe versions; if DocType itself is genuinely denied, check v2/resource once).
		var e *frappe.ERPNextError
		if errors.As(err, &e) && e.StatusCode == 403 {
			// Still try v2 meta in case getdoctype is restricted differently; otherwise return original error.
			if v2, v2Err := client.GetDocTypeMetaV2(ctx, doctype); v2Err == nil {
				if built := buildFromV2Meta(v2, doctype, userRoles); built != nil {
					if cache != nil {
						cache.Put(settings, doctype, built)
					}
					return built, nil
				}
			}
			return nil, err
		}
	}

	// 2. Secondary path: Frappe v2 /api/v2/doctype/{dt}/meta.
	if v2, err := client.GetDocTypeMetaV2(ctx, doctype); err == nil {
		if built := buildFromV2Meta(v2, doctype, userRoles); built != nil {
			if cache != nil {
				cache.Put(settings, doctype, built)
			}
			return built, nil
		}
	}

	// 3. Tertiary fallback for older Frappe instances (requires DocType/Custom Field/Property Setter access).
	doc, err := client.GetDocTypeResource(ctx, doctype)
	if err != nil {
		return nil, err
	}
	customFields, _ := client.GetCustomFields(ctx, doctype)
	propSetters, _ := client.GetPropertySetters(ctx, doctype)
	built := buildFromResourceFallback(doc, customFields, propSetters, userRoles)
	if cache != nil {
		cache.Put(settings, doctype, built)
	}
	return built, nil
}

// FilterSchema filters a loaded schema's fields by case-insensitive keyword match against
// fieldname, label, label_zh, options, and description.
func FilterSchema(full map[string]any, query string) map[string]any {
	q := strings.TrimSpace(query)
	if q == "" {
		return full
	}
	needle := strings.ToLower(q)
	out := deepCopyMap(full)
	rawFields, _ := out["fields"].([]map[string]any)
	if rawFields == nil {
		// Handle []any if deserialized via JSON.
		if anyFields, ok := out["fields"].([]any); ok {
			for _, item := range anyFields {
				if m, ok := item.(map[string]any); ok {
					rawFields = append(rawFields, m)
				}
			}
		}
	}
	matched := make([]map[string]any, 0)
	for _, f := range rawFields {
		if fieldMatchesQuery(f, needle) {
			matched = append(matched, f)
		}
	}
	out["query"] = q
	out["total_field_count"] = len(rawFields)
	out["matched_field_count"] = len(matched)
	out["fields"] = matched
	return out
}

func fieldMatchesQuery(f map[string]any, needle string) bool {
	for _, key := range []string{"fieldname", "label", "label_zh", "options", "description"} {
		if v, ok := f[key].(string); ok && strings.Contains(strings.ToLower(v), needle) {
			return true
		}
	}
	return false
}

func buildFromGetDocType(payload map[string]any, targetDT string, userRoles map[string]struct{}, settings config.Settings, cache *Cache) map[string]any {
	docsRaw, _ := payload["docs"].([]any)
	if len(docsRaw) == 0 {
		// Some wrappers nest under message.docs.
		if msg, ok := payload["message"].(map[string]any); ok {
			docsRaw, _ = msg["docs"].([]any)
		}
	}
	if len(docsRaw) == 0 {
		return nil
	}

	// Gather localized translations from top-level payload and every doc.__messages.
	translations := make(map[string]string)
	collectTranslations(translations, payload["__messages"])
	if msg, ok := payload["message"].(map[string]any); ok {
		collectTranslations(translations, msg["__messages"])
	}

	var mainDoc map[string]any
	var allDocs []map[string]any
	for _, raw := range docsRaw {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		collectTranslations(translations, m["__messages"])
		allDocs = append(allDocs, m)
		if strings.EqualFold(strVal(m["name"]), targetDT) {
			mainDoc = m
		}
	}
	if mainDoc == nil && len(allDocs) > 0 {
		mainDoc = allDocs[0]
	}
	if mainDoc == nil {
		return nil
	}

	mainName := strVal(mainDoc["name"])
	mainSchema := buildCompactSchema(mainDoc, translations, userRoles, "getdoctype")

	// Extract child table parent relationships from table fields & cache child docs.
	if cache != nil {
		if childTables, ok := mainSchema["child_tables"].(map[string]string); ok {
			for _, childDT := range childTables {
				if childDT == "" {
					continue
				}
				cache.RecordChildParent(settings, childDT, mainName)
				for _, sub := range allDocs {
					if strings.EqualFold(strVal(sub["name"]), childDT) {
						subSchema := buildCompactSchema(sub, translations, userRoles, "getdoctype")
						subSchema["parent_doctype"] = mainName
						cache.Put(settings, childDT, subSchema)
					}
				}
			}
		}
	}
	return mainSchema
}

func buildFromV2Meta(payload map[string]any, targetDT string, userRoles map[string]struct{}) map[string]any {
	doc, ok := payload["data"].(map[string]any)
	if !ok || len(doc) == 0 {
		return nil
	}
	translations := make(map[string]string)
	collectTranslations(translations, payload["__messages"])
	collectTranslations(translations, doc["__messages"])
	if strVal(doc["name"]) == "" {
		doc["name"] = targetDT
	}
	return buildCompactSchema(doc, translations, userRoles, "v2_meta")
}

func buildFromResourceFallback(doc map[string]any, customFields, propSetters []map[string]any, userRoles map[string]struct{}) map[string]any {
	merged := deepCopyMap(doc)
	fieldMap := make(map[string]map[string]any)
	order := make([]string, 0)

	addField := func(f map[string]any) {
		fn := strVal(f["fieldname"])
		if fn == "" {
			return
		}
		if _, exists := fieldMap[fn]; !exists {
			order = append(order, fn)
		}
		fieldMap[fn] = deepCopyMap(f)
	}

	if rawFields, ok := doc["fields"].([]any); ok {
		for _, item := range rawFields {
			if f, ok := item.(map[string]any); ok {
				addField(f)
			}
		}
	}
	for _, cf := range customFields {
		addField(cf)
	}
	// Apply Property Setter overrides cleanly.
	for _, ps := range propSetters {
		fn := strVal(ps["field_name"])
		prop := strVal(ps["property"])
		val := ps["value"]
		if fn == "" || prop == "" {
			continue
		}
		f, ok := fieldMap[fn]
		if !ok {
			continue
		}
		switch prop {
		case "reqd", "read_only", "hidden", "in_list_view", "in_standard_filter", "permlevel", "length":
			f[prop] = intVal(val)
		default:
			f[prop] = val
		}
	}

	fieldsList := make([]any, 0, len(order))
	for _, fn := range order {
		fieldsList = append(fieldsList, fieldMap[fn])
	}
	merged["fields"] = fieldsList
	return buildCompactSchema(merged, nil, userRoles, "resource_fallback")
}

func buildCompactSchema(doc map[string]any, translations map[string]string, userRoles map[string]struct{}, source string) map[string]any {
	perms, permLevels := computeEffectivePermissions(doc["permissions"], userRoles)

	rawFields, _ := doc["fields"].([]any)
	fields := make([]map[string]any, 0, len(rawFields))
	requiredFields := make([]string, 0)
	linkFields := make([]string, 0)
	selectFields := make([]string, 0)
	tableFields := make([]string, 0)
	childTables := make(map[string]string)

	for _, item := range rawFields {
		f, ok := item.(map[string]any)
		if !ok {
			continue
		}
		fn := strVal(f["fieldname"])
		ft := strVal(f["fieldtype"])
		if fn == "" {
			continue
		}
		if _, isLayout := layoutFieldTypes[ft]; isLayout {
			continue
		}

		label := strVal(f["label"])
		labelZH := lookupTranslation(label, translations)
		opts := strVal(f["options"])
		reqd := boolVal(f["reqd"])
		readOnly := boolVal(f["read_only"])
		hidden := boolVal(f["hidden"])
		permlevel := intVal(f["permlevel"])

		canRead, canWrite := fieldAccess(permlevel, readOnly, perms, permLevels)

		compact := map[string]any{
			"fieldname": fn,
			"label":     label,
			"fieldtype": ft,
			"can_read":  canRead,
			"can_write": canWrite,
		}
		if labelZH != "" && labelZH != label {
			compact["label_zh"] = labelZH
		}
		if opts != "" {
			compact["options"] = opts
		}
		if ft == "Select" && opts != "" {
			var sel []string
			for _, line := range strings.Split(opts, "\n") {
				if line != "" {
					sel = append(sel, line)
				}
			}
			if len(sel) > 0 {
				compact["select_options"] = sel
			}
		}
		if reqd {
			compact["reqd"] = true
		}
		if readOnly {
			compact["read_only"] = true
		}
		if hidden {
			compact["hidden"] = true
		}
		if permlevel > 0 {
			compact["permlevel"] = permlevel
		}
		if boolVal(f["in_list_view"]) {
			compact["in_list_view"] = true
		}
		if boolVal(f["in_standard_filter"]) {
			compact["in_standard_filter"] = true
		}
		if def := f["default"]; def != nil && strVal(def) != "" {
			compact["default"] = def
		}
		if dep := strVal(f["depends_on"]); dep != "" {
			compact["depends_on"] = dep
		}
		if mdep := strVal(f["mandatory_depends_on"]); mdep != "" {
			compact["mandatory_depends_on"] = mdep
		}
		if desc := strVal(f["description"]); desc != "" {
			compact["description"] = desc
		}

		fields = append(fields, compact)

		if reqd && !readOnly {
			requiredFields = append(requiredFields, fn)
		}
		if (ft == "Link" || ft == "Dynamic Link") && opts != "" {
			linkFields = append(linkFields, fn)
		}
		if ft == "Select" {
			selectFields = append(selectFields, fn)
		}
		if ft == "Table" || ft == "Table MultiSelect" {
			tableFields = append(tableFields, fn)
			if opts != "" {
				childTables[fn] = opts
			}
		}
	}

	name := strVal(doc["name"])
	dtLabelZH := lookupTranslation(name, translations)
	if dtLabelZH == "" {
		dtLabelZH = builtinDocTypeZH(name)
	}

	out := map[string]any{
		"name":            name,
		"module":          strVal(doc["module"]),
		"is_submittable":  boolVal(doc["is_submittable"]),
		"is_single":       boolVal(doc["issingle"]),
		"is_table":        boolVal(doc["istable"]),
		"is_tree":         boolVal(doc["is_tree"]),
		"schema_source":   source,
		"permissions":     perms,
		"required_fields": requiredFields,
		"link_fields":     linkFields,
		"select_fields":   selectFields,
		"table_fields":    tableFields,
		"child_tables":    childTables,
		"field_count":     len(fields),
		"fields":          fields,
	}
	if dtLabelZH != "" && dtLabelZH != name {
		out["label_zh"] = dtLabelZH
	}
	return out
}

type permLevelAccess struct {
	read  bool
	write bool
}

func computeEffectivePermissions(rawPerms any, userRoles map[string]struct{}) (map[string]any, map[int]permLevelAccess) {
	perms := map[string]any{
		"read":   false,
		"write":  false,
		"create": false,
		"submit": false,
		"cancel": false,
		"delete": false,
		"amend":  false,
		"select": false,
	}
	levels := make(map[int]permLevelAccess)

	rows, _ := rawPerms.([]any)
	if len(rows) == 0 {
		// If getdoctype returned without explicit perm rows (e.g. Administrator or child table), default read=true.
		perms["read"] = true
		levels[0] = permLevelAccess{read: true, write: true}
		return perms, levels
	}

	hasRoleFilter := len(userRoles) > 0
	isSysMgr := false
	if _, ok := userRoles["Administrator"]; ok {
		isSysMgr = true
	}
	if _, ok := userRoles["System Manager"]; ok {
		isSysMgr = true
	}

	matchedAny := false
	for _, raw := range rows {
		r, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role := strVal(r["role"])
		if hasRoleFilter && !isSysMgr && role != "" && role != "All" {
			if _, has := userRoles[role]; !has {
				continue
			}
		}
		matchedAny = true
		lvl := intVal(r["permlevel"])
		la := levels[lvl]
		if boolVal(r["read"]) {
			la.read = true
		}
		if boolVal(r["write"]) {
			la.write = true
			la.read = true
		}
		levels[lvl] = la

		if lvl == 0 {
			for _, key := range []string{"read", "write", "create", "submit", "cancel", "delete", "amend", "select"} {
				if boolVal(r[key]) {
					perms[key] = true
				}
			}
		}
	}

	if !matchedAny && !hasRoleFilter {
		perms["read"] = true
		levels[0] = permLevelAccess{read: true, write: false}
	}
	if isSysMgr {
		// Administrator/System Manager has full level-0 access when perm rows omit explicit Administrator entries.
		if _, ok := userRoles["Administrator"]; ok {
			for _, key := range []string{"read", "write", "create", "submit", "cancel", "delete", "amend", "select"} {
				perms[key] = true
			}
			levels[0] = permLevelAccess{read: true, write: true}
		}
	}
	return perms, levels
}

func fieldAccess(permlevel int, readOnly bool, perms map[string]any, levels map[int]permLevelAccess) (canRead, canWrite bool) {
	if la, ok := levels[permlevel]; ok {
		canRead = la.read
		canWrite = la.write && !readOnly
		return canRead, canWrite
	}
	if permlevel == 0 {
		canRead = boolVal(perms["read"]) || boolVal(perms["select"])
		canWrite = boolVal(perms["write"]) && !readOnly
		return canRead, canWrite
	}
	return false, false
}

func loadUserRolesBestEffort(ctx context.Context, client *frappe.Client, cache *Cache) map[string]struct{} {
	settings := client.Settings()
	if cache != nil {
		if cached, ok := cache.GetRoles(settings); ok {
			return cached
		}
	}
	roles := make(map[string]struct{})
	user, err := client.GetLoggedUser(ctx)
	if err != nil || user == "" {
		return roles
	}
	if strings.EqualFold(user, "Administrator") {
		roles["Administrator"] = struct{}{}
		roles["System Manager"] = struct{}{}
		roles["All"] = struct{}{}
		if cache != nil {
			cache.PutRoles(settings, roles)
		}
		return roles
	}
	// Try reading Has Role for current user (works cleanly if permitted; silent no-op on 403).
	if resp, err := client.RequestRawNoTriage(ctx, "POST", "/api/method/frappe.client.get_list", nil, map[string]any{
		"doctype":           "Has Role",
		"parent":            "User",
		"fields":            []string{"role"},
		"filters":           map[string]any{"parent": user},
		"limit_page_length": 200,
	}); err == nil {
		if list, ok := resp["message"].([]any); ok {
			for _, item := range list {
				if m, ok := item.(map[string]any); ok {
					if r := strVal(m["role"]); r != "" {
						roles[r] = struct{}{}
					}
				}
			}
		}
	}
	if len(roles) > 0 {
		roles["All"] = struct{}{}
		if cache != nil {
			cache.PutRoles(settings, roles)
		}
	}
	return roles
}

func collectTranslations(dst map[string]string, raw any) {
	m, ok := raw.(map[string]any)
	if !ok {
		return
	}
	for k, v := range m {
		if s, ok := v.(string); ok && s != "" {
			dst[k] = s
		}
	}
}

func lookupTranslation(label string, translations map[string]string) string {
	if label == "" {
		return ""
	}
	if len(translations) > 0 {
		if zh, ok := translations[label]; ok && zh != "" {
			return zh
		}
	}
	if zh, ok := standardERPNextFieldLabelsZH[label]; ok {
		return zh
	}
	return ""
}

// Generic standard ERPNext / Frappe English -> Chinese field label glossary fallback
// used when Frappe 16's getdoctype response omits __messages on API token calls.
var standardERPNextFieldLabelsZH = map[string]string{
	"Customer":                  "客户",
	"Customer Name":             "客户名称",
	"Customer Group":            "客户组",
	"Customer Address":          "客户地址",
	"Customer's Purchase Order": "客户采购订单号",
	"Customer's Purchase Order Date": "客户采购订单日期",
	"Supplier":                  "供应商",
	"Supplier Name":             "供应商名称",
	"Supplier Group":            "供应商组",
	"Company":                   "公司",
	"Series":                    "编号规则",
	"Status":                    "状态",
	"Order Type":                "订单类型",
	"Date":                      "日期",
	"Transaction Date":          "单据日期",
	"Posting Date":              "过账日期",
	"Posting Time":              "过账时间",
	"Delivery Date":             "交货日期",
	"Required By":               "需求日期",
	"Schedule Date":             "计划日期",
	"Currency":                  "币种",
	"Exchange Rate":             "汇率",
	"Price List":                "价格表",
	"Selling Price List":        "销售价格表",
	"Buying Price List":         "采购价格表",
	"Item":                      "物料",
	"Item Code":                 "物料编码",
	"Item Name":                 "物料名称",
	"Item Group":                "物料组",
	"Description":               "描述",
	"Quantity":                  "数量",
	"Qty":                       "数量",
	"UOM":                       "计量单位",
	"Stock UOM":                 "库存计量单位",
	"Rate":                      "单价",
	"Amount":                    "金额",
	"Total":                     "合计",
	"Total Qty":                 "总数量",
	"Net Total":                 "净合计",
	"Grand Total":               "总计",
	"Rounded Total":             "舍入总计",
	"Warehouse":                 "仓库",
	"Set Source Warehouse":      "默认来源仓库",
	"Set Target Warehouse":      "默认目标仓库",
	"Source Warehouse":          "来源仓库",
	"Target Warehouse":          "目标仓库",
	"Items":                     "物料明细",
	"Taxes and Charges":         "税费明细",
	"Sales Taxes and Charges":   "销售税费",
	"Purchase Taxes and Charges": "采购税费",
	"Terms and Conditions":      "条款和条件",
	"Remarks":                   "备注",
	"Notes":                     "备注",
	"Project":                   "项目",
	"Cost Center":               "成本中心",
	"Account":                   "会计科目",
	"Territory":                 "区域",
	"Contact Person":            "联系人",
	"Address":                   "地址",
	"Shipping Address":          "收货地址",
	"Billing Address":           "开票地址",
	"Work Order":                "工单",
	"Production Item":           "生产物料",
	"BOM No":                    "物料清单编号",
	"Operations":                "工序",
	"Operation":                 "工序",
	"Workstation":               "工作站",
	"Batch No":                  "批次号",
	"Serial No":                 "序列号",
	"Quality Inspection":        "质量检验",
	"Quality Inspection Template": "质检模板",
	"Inspection Type":           "检验类型",
	"Reference Type":            "参考单据类型",
	"Reference Name":            "参考单据号",
	"Workflow State":            "工作流状态",
	"Amended From":              "修订自",
	"Employee":                  "员工",
	"Department":                "部门",
	"Sales Partner":             "销售伙伴",
	"Sales Team":                "销售团队",
	"Payment Terms Template":    "付款条款模板",
	"Advance Paid":              "预付金额",
	"Per Delivered":             "交货百分比",
	"Per Billed":                "开票百分比",
	"Delivery Status":           "交货状态",
	"Billing Status":            "开票状态",
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprintf("%v", v)
}

func boolVal(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		s := strings.TrimSpace(strings.ToLower(x))
		return s != "" && s != "0" && s != "false"
	default:
		return true
	}
}

func intVal(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}
