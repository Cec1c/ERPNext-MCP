package schema

import (
	"context"
	"sort"
	"strings"

	"github.com/Cec1c/ERPNext-MCP/internal/frappe"
)

// Generic standard ERPNext / Frappe English <-> Chinese DocType glossary.
// Strictly ERPNext/Frappe built-in DocTypes only (zero tenant-specific custom business logic).
var standardERPNextDocTypesZH = map[string][]string{
	"Item":                        {"物料", "产品", "商品", "货品"},
	"Item Group":                  {"物料组", "物料分类"},
	"Item Price":                  {"物料价格", "价格表"},
	"UOM":                         {"计量单位", "单位"},
	"Warehouse":                   {"仓库"},
	"Bin":                         {"库位", "库存余额", "实时库存"},
	"Batch":                       {"批次"},
	"Serial No":                   {"序列号"},
	"Stock Entry":                 {"库存凭证", "出入库单", "领料单", "调拨单", "完工入库"},
	"Stock Entry Detail":          {"库存凭证明细"},
	"Stock Ledger Entry":          {"库存台账", "库存分类账"},
	"Stock Reconciliation":        {"库存盘点", "库存调整"},
	"Material Request":            {"物料需求", "请购单", "领料申请"},
	"Material Request Item":       {"物料需求明细"},
	"Delivery Note":               {"交货单", "送货单", "出库单", "发货单"},
	"Delivery Note Item":          {"交货单明细"},
	"Purchase Receipt":            {"采购收货单", "收货单", "入库单"},
	"Purchase Receipt Item":       {"采购收货单明细"},
	"Customer":                    {"客户"},
	"Customer Group":              {"客户组"},
	"Supplier":                    {"供应商"},
	"Supplier Group":              {"供应商组"},
	"Quotation":                   {"报价单"},
	"Quotation Item":              {"报价单明细"},
	"Sales Order":                 {"销售订单"},
	"Sales Order Item":            {"销售订单明细"},
	"Sales Invoice":               {"销售发票"},
	"Sales Invoice Item":          {"销售发票明细"},
	"Purchase Order":              {"采购订单"},
	"Purchase Order Item":         {"采购订单明细"},
	"Purchase Invoice":            {"采购发票"},
	"Purchase Invoice Item":       {"采购发票明细"},
	"BOM":                         {"物料清单", "配方"},
	"BOM Item":                    {"物料清单明细"},
	"BOM Operation":               {"物料清单工序"},
	"Routing":                     {"工艺路线"},
	"Operation":                   {"工序"},
	"Workstation":                 {"工作站", "工位", "机台"},
	"Work Order":                  {"工单", "生产工单", "制造工单"},
	"Work Order Item":             {"工单物料"},
	"Work Order Operation":        {"工单工序"},
	"Production Plan":             {"生产计划"},
	"Job Card":                    {"工序卡", "报工单", "派工单"},
	"Subcontracting Order":        {"委外订单", "外协订单"},
	"Subcontracting Receipt":      {"委外收货单", "外协入库"},
	"Quality Inspection":          {"质量检验", "质检", "质检单", "检验单"},
	"Quality Inspection Template": {"质量检验模板", "质检模板", "检验标准"},
	"Quality Inspection Reading":  {"质检读数", "检验项"},
	"Quality Goal":                {"质量目标"},
	"Quality Procedure":           {"质量程序"},
	"Quality Review":              {"质量评审"},
	"Quality Action":              {"质量改进", "质量措施"},
	"Non Conformance":             {"不合格品", "不合格报告"},
	"Company":                     {"公司"},
	"Account":                     {"会计科目", "科目"},
	"Cost Center":                 {"成本中心"},
	"GL Entry":                    {"总账分录", "会计分录"},
	"Journal Entry":               {"日记账", "凭证"},
	"Payment Entry":               {"付款单", "收款单", "收付款"},
	"Price List":                  {"价格表"},
	"Currency":                    {"币种", "货币"},
	"Fiscal Year":                 {"会计年度"},
	"Employee":                    {"员工"},
	"Department":                  {"部门"},
	"Designation":                 {"职位"},
	"Project":                     {"项目"},
	"Task":                        {"任务"},
	"Timesheet":                   {"工时单"},
	"Asset":                       {"固定资产", "资产"},
	"User":                        {"用户"},
	"Role":                        {"角色"},
	"Role Profile":                {"角色配置", "岗位角色"},
	"Module Profile":              {"模块配置"},
	"User Permission":             {"用户权限", "数据权限"},
	"Custom DocPerm":              {"自定义权限", "单据权限"},
	"Print Format":                {"打印格式", "打印模板"},
	"Report":                      {"报表"},
	"Workspace":                   {"工作区"},
	"Server Script":               {"服务端脚本"},
	"Client Script":               {"客户端脚本"},
	"Workflow":                    {"工作流", "审批流"},
	"Notification":                {"通知"},
	"File":                        {"文件", "附件"},
	"Comment":                     {"评论"},
	"ToDo":                        {"待办"},
	"Error Log":                   {"错误日志"},
	"Scheduled Job Type":          {"定时任务"},
	"Address":                     {"地址"},
	"Contact":                     {"联系人"},
	"Lead":                        {"线索"},
	"Opportunity":                 {"商机"},
}

func builtinDocTypeZH(dt string) string {
	if aliases, ok := standardERPNextDocTypesZH[dt]; ok && len(aliases) > 0 {
		return aliases[0]
	}
	return ""
}

// ResolveDocType searches accessible DocTypes & localized Chinese/English labels for the logged-in user
// using non-admin-safe Frappe endpoints, returning fuzzy matches with effective permissions.
func ResolveDocType(ctx context.Context, client *frappe.Client, cache *Cache, query string, limit int) (map[string]any, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	catalog := loadAccessibleCatalog(ctx, client, cache, query)
	q := strings.TrimSpace(query)
	qLower := strings.ToLower(q)

	type scored struct {
		item  CatalogItem
		score int
	}
	matches := make([]scored, 0)
	for _, item := range catalog {
		score := scoreCatalogItem(item, qLower)
		if qLower == "" || score > 0 {
			matches = append(matches, scored{item: item, score: score})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].item.DocType < matches[j].item.DocType
	})
	if len(matches) > limit {
		matches = matches[:limit]
	}

	// Enrich top matches (up to 5) with real live permissions and localized label via getdoctype.
	out := make([]map[string]any, 0, len(matches))
	enrichLimit := 5
	if len(matches) < enrichLimit {
		enrichLimit = len(matches)
	}
	for i, m := range matches {
		entry := map[string]any{
			"doctype": m.item.DocType,
			"score":   m.score,
		}
		if m.item.LabelZH != "" {
			entry["label_zh"] = m.item.LabelZH
		}
		if m.item.Module != "" {
			entry["module"] = m.item.Module
		}
		if m.item.IsTable {
			entry["is_table"] = true
		}
		if i < enrichLimit {
			if sc, err := LoadDocTypeSchema(ctx, client, cache, m.item.DocType); err == nil {
				if perms, ok := sc["permissions"]; ok {
					entry["permissions"] = perms
				}
				if zh, ok := sc["label_zh"].(string); ok && zh != "" {
					entry["label_zh"] = zh
				}
				if mod, ok := sc["module"].(string); ok && mod != "" {
					entry["module"] = mod
				}
				if isTbl, ok := sc["is_table"].(bool); ok && isTbl {
					entry["is_table"] = true
				}
			}
		}
		out = append(out, entry)
	}

	return map[string]any{
		"ok":                 true,
		"query":              query,
		"count":              len(out),
		"total_catalog_size": len(catalog),
		"matches":            out,
	}, nil
}

func loadAccessibleCatalog(ctx context.Context, client *frappe.Client, cache *Cache, query string) []CatalogItem {
	settings := client.Settings()
	var base []CatalogItem
	if cache != nil {
		if cached, ok := cache.GetCatalog(settings); ok {
			base = cached
		}
	}

	byName := make(map[string]CatalogItem)
	mergeItem := func(it CatalogItem) {
		if it.DocType == "" {
			return
		}
		existing, ok := byName[it.DocType]
		if !ok {
			if it.LabelZH == "" {
				it.LabelZH = builtinDocTypeZH(it.DocType)
			}
			byName[it.DocType] = it
			return
		}
		if existing.Module == "" && it.Module != "" {
			existing.Module = it.Module
		}
		if existing.LabelZH == "" && it.LabelZH != "" {
			existing.LabelZH = it.LabelZH
		}
		if it.IsTable {
			existing.IsTable = true
		}
		byName[it.DocType] = existing
	}

	if len(base) > 0 {
		for _, it := range base {
			mergeItem(it)
		}
	} else {
		// 1. Non-admin-safe search_link on DocType (respects user permissions and returns server-translated label + module!).
		if links, err := client.SearchLink(ctx, "DocType", "", nil, 500); err == nil {
			for _, row := range links {
				mergeItem(catalogItemFromSearchLink(row))
			}
		}

		// 2. Non-admin-safe workspace sidebar items (yields DocTypes + localized titles for Desk users).
		if resp, err := client.RequestRawNoTriage(ctx, "GET", "/api/method/frappe.desk.desktop.get_workspace_sidebar_items", nil, nil); err == nil {
			extractWorkspaceDocTypes(resp, mergeItem)
		}

		// 3. Optional non-fatal DocType list (enriches module/istable when permitted; ignored on 403).
		if rows, err := client.ListDocs(ctx, frappe.ListOptions{
			DocType: "DocType",
			Fields:  []any{"name", "module", "istable"},
			Limit:   1000,
			Offset:  0,
		}); err == nil {
			for _, r := range rows {
				mergeItem(CatalogItem{
					DocType: strVal(r["name"]),
					Module:  strVal(r["module"]),
					IsTable: boolVal(r["istable"]),
				})
			}
		}

		// 4. Optional Translation table lookup for zh labels (enriches custom DocTypes with Chinese translations).
		zhMap := loadZHTranslationsBestEffort(ctx, client)
		if len(zhMap) > 0 {
			for dt, it := range byName {
				if zh, ok := zhMap[dt]; ok && zh != "" {
					it.LabelZH = zh
					byName[dt] = it
				}
			}
		}

		// 5. If catalog is empty (e.g. heavily restricted mock/user), seed standard ERPNext names
		//    only if they don't overwrite server-discovered entries.
		if len(byName) == 0 {
			for dt, aliases := range standardERPNextDocTypesZH {
				mergeItem(CatalogItem{DocType: dt, LabelZH: aliases[0]})
			}
		}

		// Cache built catalog.
		items := make([]CatalogItem, 0, len(byName))
		for _, it := range byName {
			items = append(items, it)
		}
		if cache != nil && len(items) > 0 {
			cache.PutCatalog(settings, items)
		}
	}

	// Targeted live search_link with the exact query (returns Frappe server-side translated matches for ANY custom or standard DocType!).
	if q := strings.TrimSpace(query); q != "" {
		if links, err := client.SearchLink(ctx, "DocType", q, nil, 50); err == nil {
			for _, row := range links {
				it := catalogItemFromSearchLink(row)
				if it.DocType != "" {
					// Always prefer live search_link translated label over empty or generic fallback.
					if prev, ok := byName[it.DocType]; ok {
						if it.LabelZH != "" {
							prev.LabelZH = it.LabelZH
						}
						if it.Module != "" && prev.Module == "" {
							prev.Module = it.Module
						}
						byName[it.DocType] = prev
					} else {
						mergeItem(it)
					}
				}
			}
		}
	}

	out := make([]CatalogItem, 0, len(byName))
	for _, it := range byName {
		out = append(out, it)
	}
	return out
}

func catalogItemFromSearchLink(row map[string]any) CatalogItem {
	dt := strVal(row["value"])
	if dt == "" {
		dt = strVal(row["name"])
	}
	label := strings.TrimSpace(strVal(row["label"]))
	desc := strings.TrimSpace(strVal(row["description"]))
	labelZH := ""
	if label != "" && label != dt {
		labelZH = label
	} else if desc != "" && desc != dt && containsCJK(desc) {
		labelZH = desc
	}
	mod := ""
	if desc != "" && desc != labelZH {
		mod = desc
	}
	return CatalogItem{DocType: dt, Module: mod, LabelZH: labelZH}
}

func loadZHTranslationsBestEffort(ctx context.Context, client *frappe.Client) map[string]string {
	zhMap := make(map[string]string)
	// Query Translation DocType for zh custom/site translations (silently ignored on 403 for non-admins).
	if rows, err := client.ListDocs(ctx, frappe.ListOptions{
		DocType: "Translation",
		Fields:  []any{"source_text", "translated_text"},
		Filters: map[string]any{"language": "zh"},
		Limit:   1000,
		Offset:  0,
	}); err == nil {
		for _, r := range rows {
			src := strVal(r["source_text"])
			dst := strVal(r["translated_text"])
			if src != "" && dst != "" {
				zhMap[src] = dst
			}
		}
	}
	return zhMap
}

func extractWorkspaceDocTypes(v any, merge func(CatalogItem)) {
	switch x := v.(type) {
	case map[string]any:
		if strings.EqualFold(strVal(x["link_type"]), "DocType") || strings.EqualFold(strVal(x["type"]), "DocType") {
			dt := strVal(x["link_to"])
			if dt == "" {
				dt = strVal(x["name"])
			}
			label := strVal(x["label"])
			if label == "" {
				label = strVal(x["title"])
			}
			labelZH := ""
			if containsCJK(label) {
				labelZH = label
			}
			if dt != "" {
				merge(CatalogItem{DocType: dt, LabelZH: labelZH})
			}
		}
		for _, val := range x {
			extractWorkspaceDocTypes(val, merge)
		}
	case []any:
		for _, item := range x {
			extractWorkspaceDocTypes(item, merge)
		}
	}
}

func scoreCatalogItem(item CatalogItem, qLower string) int {
	if qLower == "" {
		return 1
	}
	dtLower := strings.ToLower(item.DocType)
	zhLower := strings.ToLower(item.LabelZH)

	best := 0
	scoreCandidate := func(cand string, weight int) {
		if cand == "" {
			return
		}
		switch {
		case cand == qLower:
			if 100+weight > best {
				best = 100 + weight
			}
		case strings.HasPrefix(cand, qLower):
			if 80+weight > best {
				best = 80 + weight
			}
		case strings.Contains(cand, qLower):
			if 60+weight > best {
				best = 60 + weight
			}
		case strings.Contains(qLower, cand) && len([]rune(cand)) >= 2:
			if 45+weight > best {
				best = 45 + weight
			}
		}
	}

	scoreCandidate(dtLower, 5)
	scoreCandidate(zhLower, 10)

	// Built-in standard ERPNext Chinese aliases.
	if aliases, ok := standardERPNextDocTypesZH[item.DocType]; ok {
		for _, alias := range aliases {
			scoreCandidate(strings.ToLower(alias), 8)
		}
	}

	// Tokenized multi-word match (e.g. "sales order" or "quality insp").
	tokens := strings.Fields(qLower)
	if len(tokens) > 1 {
		allMatch := true
		for _, tok := range tokens {
			if !strings.Contains(dtLower, tok) && !strings.Contains(zhLower, tok) {
				allMatch = false
				break
			}
		}
		if allMatch && best < 55 {
			best = 55
		}
	}

	// Fuzzy edit-distance tolerance for English typos (e.g. "Sales Ordr" -> "Sales Order").
	if best == 0 && !containsCJK(qLower) && len(qLower) >= 4 {
		dist := levenshtein(qLower, dtLower)
		maxDist := 2
		if len(qLower) >= 10 {
			maxDist = 3
		}
		if dist <= maxDist {
			best = 35 - dist*5
		}
	}
	return best
}

func containsCJK(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

func levenshtein(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

// MakeTriageEnricher connects internal/schema to internal/frappe's 403 semantic triage without import cycles.
func MakeTriageEnricher(cache *Cache) frappe.TriageEnricher {
	return func(ctx context.Context, client *frappe.Client, tctx frappe.TriageContext) frappe.TriageEnrichment {
		var out frappe.TriageEnrichment
		dt := tctx.DocType
		if dt == "" {
			return out
		}
		// Check cached parent hints first.
		if cache != nil {
			if parents := cache.ParentDocTypesFor(client.Settings(), dt); len(parents) > 0 {
				out.IsChildTable = true
				out.ParentDocTypes = parents
			}
		}

		// Probe non-admin getdoctype to distinguish: child table vs nonexistent DocType vs genuine perm denial.
		if sc, err := LoadDocTypeSchema(ctx, client, cache, dt); err == nil {
			exists := true
			out.DocTypeExists = &exists
			if isTbl, ok := sc["is_table"].(bool); ok && isTbl {
				out.IsChildTable = true
			}
			if perms, ok := sc["permissions"].(map[string]any); ok {
				out.EffectivePermissions = perms
			}
			return out
		}

		// getdoctype failed: check whether dt appears in accessible catalog or fuzzy-resolve alternatives.
		resolved, err := ResolveDocType(ctx, client, cache, dt, 5)
		if err != nil {
			return out
		}
		matches, _ := resolved["matches"].([]map[string]any)
		exactFound := false
		for _, m := range matches {
			if strings.EqualFold(strVal(m["doctype"]), dt) {
				exactFound = true
				if isTbl, ok := m["is_table"].(bool); ok && isTbl {
					out.IsChildTable = true
				}
				if perms, ok := m["permissions"].(map[string]any); ok {
					out.EffectivePermissions = perms
				}
			}
		}
		if !exactFound {
			exists := false
			out.DocTypeExists = &exists
			out.Candidates = matches
		}
		return out
	}
}
