package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/frappe"
	"github.com/Cec1c/ERPNext-MCP/internal/requests"
	"github.com/Cec1c/ERPNext-MCP/internal/schema"
	"github.com/Cec1c/ERPNext-MCP/internal/state"
)

// Text fields whose exact SHA-256 content is automatically verified during post-write readback.
var verifiableTextFields = map[string]struct{}{
	"script":       {},
	"html":         {},
	"css":          {},
	"custom_css":   {},
	"response":     {},
	"template":     {},
	"query":        {},
	"javascript":   {},
	"report_script": {},
}

// Engine prepares, reviews, and executes immutable HTTP plans through one deterministic safety boundary.
type Engine struct {
	settings config.Settings
	client   *frappe.Client
	store    *state.Store
	cache    *schema.Cache
}

func New(settings config.Settings, client *frappe.Client, store *state.Store, cache *schema.Cache) *Engine {
	return &Engine{
		settings: settings,
		client:   client,
		store:    store,
		cache:    cache,
	}
}

// Resolve expands artifact references (json_artifact_id, body_artifact_id, field_artifacts),
// verifies file attachments, enforces expected_lengths, and checks MaxArtifactBytes.
func (e *Engine) Resolve(spec requests.RequestSpec) (requests.RequestSpec, error) {
	if err := spec.Validate(); err != nil {
		return requests.RequestSpec{}, err
	}
	resolved, err := requests.CloneSpec(spec)
	if err != nil {
		return requests.RequestSpec{}, err
	}
	if spec.JSONProvided || spec.JSONBody != nil {
		resolved.JSONProvided = true
	}

	if resolved.JSONArtifactID != "" {
		raw, _, err := e.store.Get(e.settings, resolved.JSONArtifactID)
		if err != nil {
			return requests.RequestSpec{}, err
		}
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return requests.RequestSpec{}, fmt.Errorf("json_artifact_id does not contain valid JSON: %w", err)
		}
		resolved.JSONBody = parsed
		resolved.JSONProvided = true
		resolved.JSONArtifactID = ""
	}

	if resolved.BodyArtifactID != "" {
		raw, _, err := e.store.Get(e.settings, resolved.BodyArtifactID)
		if err != nil {
			return requests.RequestSpec{}, err
		}
		enc := base64.StdEncoding.EncodeToString(raw)
		resolved.BodyBase64 = &enc
		resolved.BodyArtifactID = ""
	}

	if len(resolved.FieldArtifacts) > 0 {
		bodyMap, ok := resolved.JSONBody.(map[string]any)
		if !ok || bodyMap == nil {
			bodyMap = make(map[string]any)
		}
		if resolved.FieldHashes == nil {
			resolved.FieldHashes = make(map[string]string)
		}
		for fieldName, artID := range resolved.FieldArtifacts {
			raw, _, err := e.store.Get(e.settings, artID)
			if err != nil {
				return requests.RequestSpec{}, fmt.Errorf("field_artifacts[%q]: %w", fieldName, err)
			}
			if !utf8.Valid(raw) {
				return requests.RequestSpec{}, fmt.Errorf("field_artifacts[%q] artifact %q is not valid UTF-8 text", fieldName, artID)
			}
			bodyMap[fieldName] = string(raw)
			resolved.FieldHashes[fieldName] = requests.Digest(raw)
		}
		resolved.JSONBody = bodyMap
		resolved.JSONProvided = true
		resolved.FieldArtifacts = nil
	}

	// Automatically track SHA-256 hashes for large verifiable text fields (script/html/css/etc.).
	if bodyMap, ok := resolved.JSONBody.(map[string]any); ok {
		for k, v := range bodyMap {
			if s, ok := v.(string); ok {
				if _, important := verifiableTextFields[strings.ToLower(k)]; important {
					if resolved.FieldHashes == nil {
						resolved.FieldHashes = make(map[string]string)
					}
					if _, exists := resolved.FieldHashes[k]; !exists {
						resolved.FieldHashes[k] = requests.Digest([]byte(s))
					}
				}
			}
		}
	}

	for _, f := range resolved.Files {
		if _, _, err := e.store.Get(e.settings, f.ArtifactID); err != nil {
			return requests.RequestSpec{}, fmt.Errorf("file artifact %q: %w", f.ArtifactID, err)
		}
	}

	for ptr, expectedCount := range resolved.ExpectedLengths {
		if isBoundTarget(ptr, resolved.Bindings) {
			continue
		}
		val, err := requests.Pointer(resolved.JSONBody, ptr)
		if err != nil {
			return requests.RequestSpec{}, fmt.Errorf("input completeness check failed at %s: %w", ptr, err)
		}
		arr, ok := val.([]any)
		if !ok || len(arr) != expectedCount {
			return requests.RequestSpec{}, fmt.Errorf("input completeness check failed at %s: expected %d rows", ptr, expectedCount)
		}
	}

	rawResolved, err := requests.Canonical(resolved)
	if err != nil {
		return requests.RequestSpec{}, err
	}
	if len(rawResolved) > e.settings.MaxArtifactBytes {
		return requests.RequestSpec{}, errors.New("request exceeds configured artifact size; split into explicit batches")
	}
	return resolved, nil
}

func isBoundTarget(ptr string, bindings map[string]requests.ResultBinding) bool {
	for target := range bindings {
		if ptr == target || strings.HasPrefix(ptr, target+"/") {
			return true
		}
	}
	return false
}

// PrepareOptions customizes immutable plan preparation.
type PrepareOptions struct {
	ExpectedCount   int
	Label           string
	ForceSensitive  bool
	PrefetchedDocs  map[string]map[string]any // keyed by docCacheKey(dt, name)
	ContinueOnError bool
	ExtraConditions []map[string]any
}

func docCacheKey(dt, name string) string {
	return dt + "\x00" + name
}

// Prepare resolves, preflights, computes scalar/child diffs, and freezes an immutable plan.
func (e *Engine) Prepare(ctx context.Context, specs []requests.RequestSpec, opts PrepareOptions) (map[string]any, error) {
	if len(specs) == 0 || len(specs) != opts.ExpectedCount {
		return nil, errors.New("batch length does not match expected_count, or batch is empty")
	}
	label := opts.Label
	if label == "" {
		label = "ERPNext operation"
	}

	resolvedList := make([]requests.RequestSpec, len(specs))
	for i, s := range specs {
		r, err := e.Resolve(s)
		if err != nil {
			return nil, err
		}
		resolvedList[i] = r
	}

	steps := make([]map[string]any, 0, len(resolvedList))
	conditions := make([]map[string]any, 0, len(opts.ExtraConditions))
	conditions = append(conditions, opts.ExtraConditions...)

	anySensitive := opts.ForceSensitive
	anyWrite := false

	for idx, req := range resolvedList {
		for target, binding := range req.Bindings {
			if binding.Step >= idx || !strings.HasPrefix(target, "/") {
				return nil, errors.New("bindings must target a JSON body pointer and reference an earlier step")
			}
		}
		risk, reqConds, validation, err := e.preflight(ctx, req, opts.PrefetchedDocs)
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, reqConds...)
		if risk.Level == "sensitive" {
			anySensitive = true
		}
		if risk.Level != "read" {
			anyWrite = true
		}
		steps = append(steps, map[string]any{
			"request":    req,
			"risk":       risk,
			"validation": validation,
		})
	}

	if len(steps) > 1 && anyWrite {
		anySensitive = true
	}

	payload := map[string]any{
		"target":               e.settings.ERPNextURL,
		"site":                 nilIfEmptyString(e.settings.Site),
		"env_label":            nilIfEmptyString(e.settings.EnvLabel),
		"safe_mode":            e.settings.SafeMode,
		"label":                label,
		"steps":                steps,
		"conditions":           conditions,
		"sensitive":            anySensitive,
		"has_writes":           anyWrite,
		"expected_count":       opts.ExpectedCount,
		"continue_on_error":    opts.ContinueOnError,
		"preconditions_atomic": false,
	}

	plan, err := e.store.Prepare(e.settings, payload)
	if err != nil {
		return nil, err
	}
	return e.Describe(plan), nil
}

func (e *Engine) preflight(
	ctx context.Context,
	req requests.RequestSpec,
	prefetched map[string]map[string]any,
) (requests.Risk, []map[string]any, map[string]any, error) {
	risk := requests.RiskOf(req)
	var conditions []map[string]any
	validation := map[string]any{
		"scope":                       "request_integrity",
		"business_execution_guaranteed": false,
		"issues":                      []string{},
		"not_verified":                []string{"Server hooks and external side effects"},
	}

	dt, name := requests.DocumentTarget(req.Path)
	bodyMap, bodyIsMap := req.JSONBody.(map[string]any)
	var doc map[string]any
	if dt != "" && bodyIsMap {
		doc = bodyMap
	}

	// Inspect known Frappe client mutation RPCs (insert/save/submit/cancel).
	if _, rpc, ok := strings.Cut(req.Path, "/method/"); ok && bodyIsMap {
		switch rpc {
		case "frappe.client.insert", "frappe.client.save", "frappe.client.submit", "frappe.client.cancel":
			if rawDoc, exists := bodyMap["doc"]; exists {
				switch d := rawDoc.(type) {
				case map[string]any:
					doc = d
				case string:
					var parsed map[string]any
					if json.Unmarshal([]byte(d), &parsed) == nil {
						doc = parsed
					}
				}
			}
			if doc != nil {
				if d, ok := doc["doctype"].(string); ok && d != "" {
					dt = d
				}
				if n, ok := doc["name"].(string); ok && n != "" {
					name = n
				}
				if rpc == "frappe.client.insert" {
					name = ""
				}
			} else if rpc == "frappe.client.cancel" {
				if d, ok := bodyMap["doctype"].(string); ok {
					dt = d
				}
				if n, ok := bodyMap["name"].(string); ok {
					name = n
				}
			}
		}
	}

	var proposed map[string]any
	if dt != "" && name != "" && risk.Level != "read" {
		var current map[string]any
		if prefetched != nil {
			current = prefetched[docCacheKey(dt, name)]
		}
		if current == nil {
			var err error
			current, err = e.client.GetDoc(ctx, dt, name)
			if err != nil {
				return risk, nil, nil, err
			}
		}
		curMod, _ := current["modified"].(string)
		if req.ExpectedModified != "" && curMod != req.ExpectedModified {
			return risk, nil, nil, errors.New("document changed before preflight; inspect the current document")
		}
		if doc != nil {
			if payloadMod, ok := doc["modified"].(string); ok && payloadMod != "" && payloadMod != curMod {
				return risk, nil, nil, errors.New("payload contains a stale modified timestamp")
			}
		}
		if curMod != "" {
			conditions = append(conditions, map[string]any{
				"doctype":  dt,
				"name":     name,
				"modified": curMod,
			})
		}
		if isNonZeroDocstatus(current["docstatus"]) {
			risk.Level = "sensitive"
			risk.Reason = "Mutation of a submitted/cancelled document"
		}
		if doc != nil {
			scalarDiff, childSummary := ComputeFieldDiff(current, doc)
			if len(scalarDiff) > 0 {
				validation["field_diff"] = scalarDiff
			}
			if len(childSummary) > 0 {
				validation["child_table_changes"] = childSummary
			}
			proposed = make(map[string]any, len(current)+len(doc))
			for k, v := range current {
				proposed[k] = v
			}
			for k, v := range doc {
				proposed[k] = v
			}
		}
	} else {
		proposed = doc
	}

	// Non-admin-safe schema + link preflight on creates/updates (never fails fatally on missing system-table perms).
	if dt != "" && proposed != nil && risk.Level != "read" && req.Method != "DELETE" {
		checks, err := schema.ValidateDocPayload(ctx, e.client, e.cache, dt, proposed)
		if err != nil {
			issues := validation["issues"].([]string)
			validation["issues"] = append(issues, fmt.Sprintf("Metadata validation unavailable: %v", err))
			risk.Level = "sensitive"
			risk.Reason = "Server business validation could not be completed"
		} else {
			validation["schema_and_links"] = checks
			validation["scope"] = "integrity_schema_and_links"
			if valid, _ := checks["valid"].(bool); !valid {
				issues := validation["issues"].([]string)
				validation["issues"] = append(issues, "Preflight found schema/link issues; review before attempting server execution")
				risk.Level = "sensitive"
				risk.Reason = "Preflight findings require review"
			}
		}
	}

	return risk, conditions, validation, nil
}

// requiresConfirmation evaluates the 3-tier Safe Mode policy without allowing silent downgrade.
func (e *Engine) requiresConfirmation(payload map[string]any) bool {
	planMode := toIntAny(payload["safe_mode"])
	effectiveMode := e.settings.SafeMode
	if planMode > effectiveMode {
		effectiveMode = planMode
	}
	sensitive, _ := payload["sensitive"].(bool)
	hasWrites, _ := payload["has_writes"].(bool)

	switch effectiveMode {
	case 0:
		return false
	case 1:
		return sensitive
	default: // safe_mode >= 2: strict confirmation on ALL writes and sensitive ops
		return sensitive || hasWrites
	}
}

// Describe builds a human- and agent-readable summary of a frozen plan (including field_diff and watermark).
func (e *Engine) Describe(plan state.PlanRecord) map[string]any {
	payload := plan.Payload
	rawSteps, _ := payload["steps"].([]any)
	summary := make([]map[string]any, 0, len(rawSteps))
	for i, s := range rawSteps {
		sm, ok := s.(map[string]any)
		if !ok {
			continue
		}
		reqMap, _ := sm["request"].(map[string]any)
		reqBytes := 0
		if b, err := requests.Canonical(reqMap); err == nil {
			reqBytes = len(b)
		}
		stepSummary := map[string]any{
			"index":         i,
			"method":        reqMap["method"],
			"path":          reqMap["path"],
			"risk":          sm["risk"],
			"validation":    sm["validation"],
			"request_bytes": reqBytes,
		}
		if el, ok := reqMap["expected_lengths"]; ok && el != nil {
			stepSummary["expected_lengths"] = el
		}
		if b, ok := reqMap["bindings"]; ok && b != nil {
			stepSummary["bindings"] = b
		}
		if valMap, ok := sm["validation"].(map[string]any); ok {
			if fd, ok := valMap["field_diff"]; ok {
				stepSummary["field_diff"] = fd
			}
			if cc, ok := valMap["child_table_changes"]; ok {
				stepSummary["child_table_changes"] = cc
			}
		}
		summary = append(summary, stepSummary)
	}

	out := map[string]any{
		"ok":                            true,
		"plan_id":                       plan.PlanID,
		"request_sha256":                plan.RequestSHA256,
		"status":                        plan.Status,
		"expires_at":                    plan.ExpiresAt,
		"target":                        payload["target"],
		"site":                          payload["site"],
		"label":                         payload["label"],
		"operation_count":               len(summary),
		"steps":                         summary,
		"confirmation_required":         e.requiresConfirmation(payload),
		"confirmation_source":           "agent_attestation",
		"agent_instruction":             "Show the target, env_label, exact scope, field_diff, and findings to the user. If confirmation_required is true, ask once for this entire plan and pass their actual approval text to erpnext_plan_execute.",
		"request_review":                "Use erpnext_plan_inspect (full profile) or inspect the step summary before confirming",
		"business_execution_guaranteed": false,
		"result":                        plan.Result,
	}
	if el := payload["env_label"]; el != nil && el != "" {
		out["env_label"] = el
	} else if e.settings.EnvLabel != "" {
		out["env_label"] = e.settings.EnvLabel
	}
	return out
}

// RequestOptions controls single-request execution.
type RequestOptions struct {
	DryRun         bool
	Label          string
	PrefetchedDocs map[string]map[string]any
}

// Request handles a single RequestSpec through the unified safety boundary.
// Pure reads bypass the plans table completely (zero SQLite plan bloat or cache thrashing).
func (e *Engine) Request(ctx context.Context, spec requests.RequestSpec, opts RequestOptions) (map[string]any, error) {
	resolved, err := e.Resolve(spec)
	if err != nil {
		return nil, err
	}
	if len(resolved.Bindings) > 0 {
		return nil, errors.New("response bindings require erpnext_batch_prepare")
	}
	risk := requests.RiskOf(resolved)
	if risk.Level == "read" && !opts.DryRun {
		return e.client.Send(ctx, resolved, e.store)
	}

	// Fast path under safe_mode == 0 (direct execution, still persists audit receipt & anti-replay).
	if e.settings.SafeMode == 0 && !opts.DryRun {
		label := opts.Label
		if label == "" {
			label = "Direct API call"
		}
		validation := map[string]any{"scope": "request_integrity"}
		dt, name := requests.DocumentTarget(resolved.Path)
		if dt != "" && name != "" && opts.PrefetchedDocs != nil {
			if cur := opts.PrefetchedDocs[docCacheKey(dt, name)]; cur != nil {
				if bodyMap, ok := resolved.JSONBody.(map[string]any); ok {
					fd, cs := ComputeFieldDiff(cur, bodyMap)
					if len(fd) > 0 {
						validation["field_diff"] = fd
					}
					if len(cs) > 0 {
						validation["child_table_changes"] = cs
					}
				}
			}
		}
		payload := map[string]any{
			"target":            e.settings.ERPNextURL,
			"site":              nilIfEmptyString(e.settings.Site),
			"env_label":         nilIfEmptyString(e.settings.EnvLabel),
			"safe_mode":         0,
			"label":             label,
			"steps":             []map[string]any{{"request": resolved, "risk": risk, "validation": validation}},
			"conditions":        []map[string]any{},
			"sensitive":         risk.Level == "sensitive",
			"has_writes":        risk.Level != "read",
			"expected_count":    1,
			"continue_on_error": false,
		}
		plan, err := e.store.Prepare(e.settings, payload)
		if err != nil {
			return nil, err
		}
		return e.executeInternal(ctx, plan.PlanID, plan.RequestSHA256, "", true)
	}

	prepared, err := e.Prepare(ctx, []requests.RequestSpec{resolved}, PrepareOptions{
		ExpectedCount:  1,
		Label:          opts.Label,
		PrefetchedDocs: opts.PrefetchedDocs,
	})
	if err != nil {
		return nil, err
	}
	if opts.DryRun {
		return prepared, nil
	}
	if confReq, _ := prepared["confirmation_required"].(bool); confReq {
		return prepared, nil
	}
	// Immediate execution right after preflight: skip redundant precondition get_doc recheck
	// (Frappe native `modified` optimistic lock on PUT still protects against races).
	return e.executeInternal(ctx, prepared["plan_id"].(string), prepared["request_sha256"].(string), "", true)
}

// Execute runs a frozen plan once with hash verification, anti-replay Claim(), precondition verification,
// step binding resolution, targeted cache invalidation, and post-write readback + SHA-256 verification.
func (e *Engine) Execute(ctx context.Context, planID, requestSHA256, userConfirmation string) (map[string]any, error) {
	return e.executeInternal(ctx, planID, requestSHA256, userConfirmation, false)
}

func (e *Engine) executeInternal(ctx context.Context, planID, requestSHA256, userConfirmation string, skipPreconditionRecheck bool) (map[string]any, error) {
	plan, err := e.store.Plan(e.settings, planID)
	if err != nil {
		return nil, err
	}
	if requestSHA256 != plan.RequestSHA256 {
		return nil, errors.New("approval hash does not match the frozen plan")
	}
	if plan.Status != "prepared" {
		out := map[string]any{
			"ok":       plan.Status == "completed",
			"plan_id":  planID,
			"status":   plan.Status,
			"replayed": true,
			"message":  "No request re-executed. A running/unknown plan requires reconciliation.",
			"result":   plan.Result,
		}
		e.attachWatermark(out)
		return out, nil
	}
	if plan.ExpiresAt <= float64(time.Now().UnixNano())/1e9 {
		return nil, errors.New("plan expired; prepare and review current state again")
	}

	payload := plan.Payload
	if e.requiresConfirmation(payload) {
		if strings.TrimSpace(userConfirmation) == "" {
			return e.Describe(plan), nil
		}
		if len(userConfirmation) > 4096 {
			return nil, errors.New("confirmation text exceeds 4096 characters")
		}
	}

	claimed, err := e.store.Claim(e.settings, planID, requestSHA256, userConfirmation)
	if err != nil {
		return nil, err
	}
	if !claimed {
		out := map[string]any{
			"ok":      false,
			"plan_id": planID,
			"status":  "already_claimed",
			"message": "Read plan status; do not create a replacement request to retry.",
		}
		e.attachWatermark(out)
		return out, nil
	}

	rawSteps, _ := payload["steps"].([]any)
	rawConds, _ := payload["conditions"].([]any)
	continueOnError, _ := payload["continue_on_error"].(bool)

	results := make([]map[string]any, 0, len(rawSteps))

	recordUnknown := func(err error) map[string]any {
		completed := countOK(results)
		res := map[string]any{
			"ok":                      false,
			"plan_id":                 planID,
			"status":                  "unknown",
			"completed_count":         completed,
			"steps":                   results,
			"error_type":              fmt.Sprintf("%T", err),
			"error_message":           err.Error(),
			"transaction_rolled_back": nil,
			"message":                 "Execution interrupted. Reconcile upstream state before issuing any replacement plan.",
		}
		e.attachWatermark(res)
		_ = e.store.Record(e.settings, planID, "unknown", res)
		return res
	}

	// 1. Verify all file artifacts exist before sending any mutation.
	for _, s := range rawSteps {
		spec, err := decodeStepRequest(s)
		if err != nil {
			return recordUnknown(err), nil
		}
		for _, fp := range spec.Files {
			if _, _, err := e.store.Get(e.settings, fp.ArtifactID); err != nil {
				return recordUnknown(err), nil
			}
		}
	}

	// 2. Verify preconditions (stale-modified conflict guard) unless just preflighted synchronously.
	if !skipPreconditionRecheck {
		for _, rc := range rawConds {
			cm, ok := rc.(map[string]any)
			if !ok {
				continue
			}
			dt, _ := cm["doctype"].(string)
			name, _ := cm["name"].(string)
			wantMod, _ := cm["modified"].(string)
			if dt == "" || name == "" || wantMod == "" {
				continue
			}
			doc, err := e.client.GetDoc(ctx, dt, name)
			if err != nil {
				return recordUnknown(err), nil
			}
			gotMod, _ := doc["modified"].(string)
			if gotMod != wantMod {
				res := map[string]any{
					"ok":              false,
					"plan_id":         planID,
					"status":          "conflict",
					"completed_count": 0,
					"message":         "Document changed since preflight",
					"document":        map[string]any{"doctype": dt, "name": name},
				}
				e.attachWatermark(res)
				_ = e.store.Record(e.settings, planID, "conflict", res)
				return res, nil
			}
		}
	}

	// 3. Execute steps sequentially.
	failedCount := 0
	for idx, s := range rawSteps {
		spec, err := decodeStepRequest(s)
		if err != nil {
			return recordUnknown(err), nil
		}
		stepMap, _ := s.(map[string]any)
		riskMap, _ := stepMap["risk"].(map[string]any)
		riskLevel, _ := riskMap["level"].(string)

		// Apply dynamic result bindings from earlier steps.
		for targetPtr, binding := range spec.Bindings {
			if binding.Step < 0 || binding.Step >= len(results) {
				return recordUnknown(fmt.Errorf("binding step %d out of range", binding.Step)), nil
			}
			prev := results[binding.Step]
			prevBody, _ := prev["body"].(map[string]any)
			prevArtID, _ := prevBody["artifact_id"].(string)
			rawPrev, _, err := e.store.Get(e.settings, prevArtID)
			if err != nil {
				return recordUnknown(err), nil
			}
			var parsedPrev any
			if err := json.Unmarshal(rawPrev, &parsedPrev); err != nil {
				return recordUnknown(err), nil
			}
			boundVal, err := requests.Pointer(parsedPrev, binding.Pointer)
			if err != nil {
				return recordUnknown(err), nil
			}
			if err := requests.SetPointer(spec.JSONBody, targetPtr, boundVal); err != nil {
				return recordUnknown(err), nil
			}
		}

		// Recheck expected_lengths after bindings.
		for ptr, wantLen := range spec.ExpectedLengths {
			val, err := requests.Pointer(spec.JSONBody, ptr)
			if err != nil {
				return recordUnknown(err), nil
			}
			arr, ok := val.([]any)
			if !ok || len(arr) != wantLen {
				return recordUnknown(errors.New("resolved request length differs from approved expectation")), nil
			}
		}

		resp, err := e.client.Send(ctx, spec, e.store)
		if err != nil {
			return recordUnknown(err), nil
		}

		// Targeted metadata cache invalidation (never flushes unrelated DocTypes!).
		if riskLevel != "read" && e.cache != nil {
			dt, _ := requests.DocumentTarget(spec.Path)
			if dt == "" {
				dt, _ = riskMap["doctype"].(string)
			}
			e.cache.InvalidateAfterWrite(e.settings, dt)
		}

		execBytes, _ := requests.Canonical(spec)
		stepResult := make(map[string]any, len(resp)+3)
		for k, v := range resp {
			stepResult[k] = v
		}
		stepResult["index"] = idx
		stepResult["executed_request_sha256"] = requests.Digest(execBytes)

		stepOK, _ := resp["ok"].(bool)
		if stepOK {
			rb := e.readback(ctx, spec, resp)
			stepResult["readback"] = rb
		} else {
			failedCount++
		}

		results = append(results, stepResult)
		snapshot := map[string]any{
			"plan_id":         planID,
			"completed_count": countOK(results),
			"attempted_count": len(results),
			"steps":           results,
		}
		_ = e.store.Record(e.settings, planID, "running", snapshot)

		if !stepOK && !continueOnError {
			res := map[string]any{
				"ok":                      false,
				"plan_id":                 planID,
				"status":                  "failed",
				"completed_count":         countOK(results),
				"attempted_count":         len(results),
				"failed_count":            failedCount,
				"partial_execution":       len(results) > 1,
				"transaction_rolled_back": nil,
				"message":                 "Stopped at the first upstream error; earlier requests are not rolled back.",
				"steps":                   results,
			}
			// Surface decoded error fields at top level so even large envelopes keep error_summary inline!
			for _, ek := range []string{"http_status", "error_summary", "exception_type", "errors", "warnings", "error_kind", "hint", "candidates", "effective_permissions"} {
				if v, ok := resp[ek]; ok {
					res[ek] = v
				}
			}
			e.attachWatermark(res)
			_ = e.store.Record(e.settings, planID, "failed", res)
			return res, nil
		}
	}

	allVerified := true
	for _, r := range results {
		rb, _ := r["readback"].(map[string]any)
		if v, ok := rb["verified"].(bool); !ok || !v {
			allVerified = false
			break
		}
	}

	status := "completed"
	overallOK := failedCount == 0
	if failedCount > 0 {
		if countOK(results) > 0 {
			status = "partial_failure"
		} else {
			status = "failed"
		}
	}

	finalRes := map[string]any{
		"ok":                    overallOK,
		"plan_id":               planID,
		"status":                status,
		"request_sha256":        requestSHA256,
		"completed_count":       countOK(results),
		"failed_count":          failedCount,
		"attempted_count":       len(results),
		"steps":                 results,
		"batch_atomic":          false,
		"verification_complete": overallOK && allVerified,
	}
	e.attachWatermark(finalRes)
	_ = e.store.Record(e.settings, planID, status, finalRes)
	return finalRes, nil
}

func (e *Engine) readback(ctx context.Context, spec requests.RequestSpec, resp map[string]any) map[string]any {
	dt, name := requests.DocumentTarget(spec.Path)
	data := resp["data"]
	if data == nil {
		if bodyMeta, ok := resp["body"].(map[string]any); ok {
			if artID, ok := bodyMeta["artifact_id"].(string); ok && artID != "" {
				if raw, _, err := e.store.Get(e.settings, artID); err == nil {
					_ = json.Unmarshal(raw, &data)
				}
			}
		}
	}
	var doc map[string]any
	if dm, ok := data.(map[string]any); ok {
		if d, ok := dm["data"].(map[string]any); ok {
			doc = d
		} else if m, ok := dm["message"].(map[string]any); ok {
			doc = m
		}
	}
	if doc != nil {
		if d, ok := doc["doctype"].(string); ok && d != "" {
			dt = d
		}
		if n, ok := doc["name"].(string); ok && n != "" {
			name = n
		}
	}
	if dt == "" || name == "" {
		return map[string]any{"verified": nil, "scope": "No generic readback for this method/response"}
	}

	if spec.Method == "DELETE" {
		exists, err := e.client.DocExists(ctx, dt, name)
		if err != nil {
			return map[string]any{
				"verified": false,
				"error":    err.Error(),
				"message":  "Delete succeeded; readback existence check could not be verified",
			}
		}
		return map[string]any{
			"verified": !exists,
			"exists":   exists,
			"doctype":  dt,
			"name":     name,
		}
	}

	current, err := e.client.GetDoc(ctx, dt, name)
	if err != nil {
		return map[string]any{
			"verified": false,
			"error":    err.Error(),
			"message":  "Request succeeded; readback could not be verified",
		}
	}

	var matched any
	if doc != nil {
		ok := true
		for _, k := range []string{"name", "docstatus", "modified"} {
			if dv, exists := doc[k]; exists {
				if !jsonEqual(current[k], dv) {
					ok = false
					break
				}
			}
		}
		matched = ok
	}

	rb := map[string]any{
		"verified":  matched,
		"scope":     "Document identity/status/version and verified field hashes, not accounting or stock effects",
		"doctype":   dt,
		"name":      name,
		"docstatus": current["docstatus"],
		"modified":  current["modified"],
	}

	// Content-level SHA-256 readback verification for field_artifacts and verifiable text fields!
	if len(spec.FieldHashes) > 0 {
		allFieldsOK := true
		fieldCheck := make(map[string]any, len(spec.FieldHashes))
		for fieldName, wantHash := range spec.FieldHashes {
			gotVal, _ := current[fieldName].(string)
			gotHash := requests.Digest([]byte(gotVal))
			match := gotHash == wantHash
			if !match {
				allFieldsOK = false
			}
			fieldCheck[fieldName] = map[string]any{
				"expected_sha256": wantHash,
				"actual_sha256":   gotHash,
				"matched":         match,
			}
		}
		rb["fields_verified"] = allFieldsOK
		rb["verified_field_hashes"] = fieldCheck
		if b, ok := matched.(bool); ok {
			rb["verified"] = b && allFieldsOK
		} else {
			rb["verified"] = allFieldsOK
		}
	}
	return rb
}

// UpdateDocOptions configures erpnext_doc_update.
type UpdateDocOptions struct {
	DocType          string
	Name             string
	Fields           map[string]any
	ChildOps         []ChildOp
	FieldArtifacts   map[string]string
	ExpectedModified string
	ExpectedLengths  map[string]int
	Force            bool
	DryRun           bool
}

// UpdateDoc builds and executes/prepares a document update with:
// - Row-level child_ops safe patching
// - Automatic optimistic `modified` locking EVEN when safe_mode == 0 (unless Force == true)
// - Single pre-read reused across preflight (no redundant get_doc calls!)
// - field_artifacts binding + SHA-256 readback verification
func (e *Engine) UpdateDoc(ctx context.Context, opts UpdateDocOptions) (map[string]any, error) {
	if opts.DocType == "" || opts.Name == "" {
		return nil, errors.New("doctype and name are required")
	}
	if err := ValidateChildOps(opts.ChildOps); err != nil {
		return nil, err
	}
	body := deepCloneMap(opts.Fields)
	if body == nil {
		body = make(map[string]any)
	}
	if dtVal, ok := body["doctype"].(string); ok && dtVal != "" && dtVal != opts.DocType {
		return nil, errors.New("fields.doctype must match the requested target")
	}
	if nameVal, ok := body["name"].(string); ok && nameVal != "" && nameVal != opts.Name {
		return nil, errors.New("fields.name must match the requested target")
	}

	// Read current doc once whenever optimistic lock is active (!Force), child_ops are used,
	// safe_mode >= 1, dry_run is requested, or expected_modified is supplied.
	needRead := !opts.Force || len(opts.ChildOps) > 0 || e.settings.SafeMode > 0 || opts.DryRun || opts.ExpectedModified != ""
	var prefetched map[string]map[string]any
	expectedMod := opts.ExpectedModified
	expectedLengths := make(map[string]int, len(opts.ExpectedLengths))
	for k, v := range opts.ExpectedLengths {
		expectedLengths[k] = v
	}

	if needRead {
		current, err := e.client.GetDoc(ctx, opts.DocType, opts.Name)
		if err != nil {
			return nil, err
		}
		prefetched = map[string]map[string]any{
			docCacheKey(opts.DocType, opts.Name): current,
		}
		actualMod, _ := current["modified"].(string)
		if opts.ExpectedModified != "" && opts.ExpectedModified != actualMod {
			return nil, errors.New("document changed since the supplied expected_modified")
		}
		if bodyMod, ok := body["modified"].(string); ok && bodyMod != "" && bodyMod != actualMod {
			return nil, errors.New("fields.modified is stale")
		}
		if !opts.Force && actualMod != "" {
			expectedMod = actualMod
			body["modified"] = actualMod
		}

		// Apply row-level child_ops safely on top of current document rows.
		if len(opts.ChildOps) > 0 {
			patchedTables, _, err := ApplyChildOps(current, opts.ChildOps)
			if err != nil {
				return nil, err
			}
			for tblField, rows := range patchedTables {
				if _, conflict := body[tblField]; conflict {
					return nil, fmt.Errorf("cannot supply both fields[%q] and child_ops on table %q", tblField, tblField)
				}
				body[tblField] = rows
				ptr := "/" + tblField
				if _, hasExp := expectedLengths[ptr]; !hasExp {
					expectedLengths[ptr] = len(rows)
				}
			}
		}
	}

	spec := requests.RequestSpec{
		Method:           "PUT",
		Path:             requests.ResourcePath(opts.DocType, opts.Name),
		JSONBody:         body,
		JSONProvided:     true,
		ExpectedModified: expectedMod,
		ExpectedLengths:  expectedLengths,
		FieldArtifacts:   opts.FieldArtifacts,
	}
	return e.Request(ctx, spec, RequestOptions{
		DryRun:         opts.DryRun,
		Label:          fmt.Sprintf("Update %s %s", opts.DocType, opts.Name),
		PrefetchedDocs: prefetched,
	})
}

// BatchUpdateItem represents one document update inside erpnext_doc_batch_update.
type BatchUpdateItem struct {
	DocType          string            `json:"doctype"`
	Name             string            `json:"name"`
	Fields           map[string]any    `json:"fields,omitempty"`
	ChildOps         []ChildOp         `json:"child_ops,omitempty"`
	FieldArtifacts   map[string]string `json:"field_artifacts,omitempty"`
	ExpectedModified string            `json:"expected_modified,omitempty"`
	Force            bool              `json:"force,omitempty"`
}

// BatchUpdateOptions configures erpnext_doc_batch_update.
type BatchUpdateOptions struct {
	Updates         []BatchUpdateItem
	Concurrency     int
	ContinueOnError bool
	DryRun          bool
	Label           string
}

// BatchUpdateDocs prepares (with bounded concurrent pre-fetching of modified timestamps) and
// optionally executes a multi-document update batch through the immutable plan engine.
func (e *Engine) BatchUpdateDocs(ctx context.Context, opts BatchUpdateOptions) (map[string]any, error) {
	if len(opts.Updates) == 0 {
		return nil, errors.New("updates must contain at least one document update")
	}
	conc := opts.Concurrency
	if conc <= 0 {
		conc = 1
	}
	if conc > 4 {
		return nil, errors.New("concurrency must be between 1 and 4")
	}
	for i, item := range opts.Updates {
		if item.DocType == "" || item.Name == "" {
			return nil, fmt.Errorf("updates[%d]: doctype and name are required", i)
		}
		if err := ValidateChildOps(item.ChildOps); err != nil {
			return nil, fmt.Errorf("updates[%d]: %w", i, err)
		}
	}

	// Bounded concurrent pre-fetch of current docs for optimistic modified locking + child_ops + diffs.
	prefetched := make(map[string]map[string]any)
	var mu sync.Mutex
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once

	for _, item := range opts.Updates {
		if item.Force && len(item.ChildOps) == 0 && e.settings.SafeMode == 0 && !opts.DryRun && item.ExpectedModified == "" {
			continue
		}
		key := docCacheKey(item.DocType, item.Name)
		mu.Lock()
		_, already := prefetched[key]
		if !already {
			prefetched[key] = nil // reserve
		}
		mu.Unlock()
		if already {
			continue
		}

		it := item
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			doc, err := e.client.GetDoc(ctx, it.DocType, it.Name)
			if err != nil {
				errOnce.Do(func() { firstErr = fmt.Errorf("prefetch %s %s: %w", it.DocType, it.Name, err) })
				return
			}
			mu.Lock()
			prefetched[docCacheKey(it.DocType, it.Name)] = doc
			mu.Unlock()
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	specs := make([]requests.RequestSpec, 0, len(opts.Updates))
	for i, item := range opts.Updates {
		body := deepCloneMap(item.Fields)
		if body == nil {
			body = make(map[string]any)
		}
		key := docCacheKey(item.DocType, item.Name)
		cur := prefetched[key]
		expectedMod := item.ExpectedModified
		expectedLengths := make(map[string]int)

		if cur != nil {
			actualMod, _ := cur["modified"].(string)
			if item.ExpectedModified != "" && item.ExpectedModified != actualMod {
				return nil, fmt.Errorf("updates[%d] (%s %s): document changed since expected_modified", i, item.DocType, item.Name)
			}
			if !item.Force && actualMod != "" {
				expectedMod = actualMod
				body["modified"] = actualMod
			}
			if len(item.ChildOps) > 0 {
				patched, _, err := ApplyChildOps(cur, item.ChildOps)
				if err != nil {
					return nil, fmt.Errorf("updates[%d]: %w", i, err)
				}
				for tbl, rows := range patched {
					body[tbl] = rows
					expectedLengths["/"+tbl] = len(rows)
				}
			}
		}

		specs = append(specs, requests.RequestSpec{
			Method:           "PUT",
			Path:             requests.ResourcePath(item.DocType, item.Name),
			JSONBody:         body,
			JSONProvided:     true,
			ExpectedModified: expectedMod,
			ExpectedLengths:  expectedLengths,
			FieldArtifacts:   item.FieldArtifacts,
		})
	}

	label := opts.Label
	if label == "" {
		label = fmt.Sprintf("Batch update %d documents", len(specs))
	}

	prepared, err := e.Prepare(ctx, specs, PrepareOptions{
		ExpectedCount:   len(specs),
		Label:           label,
		PrefetchedDocs:  prefetched,
		ContinueOnError: opts.ContinueOnError,
	})
	if err != nil {
		return nil, err
	}
	if opts.DryRun {
		return prepared, nil
	}
	if confReq, _ := prepared["confirmation_required"].(bool); confReq {
		return prepared, nil
	}
	return e.executeInternal(ctx, prepared["plan_id"].(string), prepared["request_sha256"].(string), "", true)
}

func (e *Engine) attachWatermark(m map[string]any) {
	m["target"] = e.settings.ERPNextURL
	if e.settings.Site != "" {
		m["site"] = e.settings.Site
	}
	if e.settings.EnvLabel != "" {
		m["env_label"] = e.settings.EnvLabel
	}
}

func decodeStepRequest(step any) (requests.RequestSpec, error) {
	sm, ok := step.(map[string]any)
	if !ok {
		return requests.RequestSpec{}, errors.New("corrupt plan step")
	}
	raw, err := json.Marshal(sm["request"])
	if err != nil {
		return requests.RequestSpec{}, err
	}
	var spec requests.RequestSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return requests.RequestSpec{}, err
	}
	return spec, nil
}

func countOK(results []map[string]any) int {
	n := 0
	for _, r := range results {
		if ok, _ := r["ok"].(bool); ok {
			n++
		}
	}
	return n
}

func isNonZeroDocstatus(v any) bool {
	switch x := v.(type) {
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	default:
		return false
	}
}

func toIntAny(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case bool:
		if x {
			return 1
		}
		return 0
	default:
		return 0
	}
}

func nilIfEmptyString(s string) any {
	if s == "" {
		return nil
	}
	return s
}
