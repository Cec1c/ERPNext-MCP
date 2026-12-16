package requests

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

// SensitiveDocTypes marks DocTypes that always classify mutations as sensitive.
// Risk classification is NOT an admission allowlist: unlisted DocTypes work freely.
var SensitiveDocTypes = map[string]struct{}{
	"user":                    {},
	"role":                    {},
	"has role":                {},
	"role profile":            {},
	"module profile":          {},
	"user permission":         {},
	"custom docperm":          {},
	"docperm":                 {},
	"system settings":         {},
	"stock settings":          {},
	"accounts settings":       {},
	"document naming settings": {},
	"doctype":                 {},
	"custom field":            {},
	"property setter":         {},
	"server script":           {},
	"client script":           {},
	"print format":            {},
	"report":                  {},
	"workspace":               {},
	"workspace sidebar":       {},
	"desktop icon":            {},
	"scheduled job type":      {},
	"workflow":                {},
	"workflow state":          {},
	"workflow action master":  {},
	"email account":           {},
	"email queue":             {},
	"communication":           {},
	"notification":            {},
	"auto email report":       {},
	"docshare":                {},
	"stock reconciliation":    {},
	"gl entry":                {},
	"stock ledger entry":      {},
}

// ReadMethods lists Frappe/ERPNext RPC methods known to be strictly read-only.
// Unlisted methods are still callable — they simply classify as sensitive under safe_mode >= 1.
var ReadMethods = map[string]struct{}{
	"frappe.auth.get_logged_user":                                       {},
	"frappe.utils.change_log.get_versions":                              {},
	"frappe.client.get":                                                 {},
	"frappe.client.get_doc":                                             {},
	"frappe.client.get_list":                                            {},
	"frappe.client.get_count":                                           {},
	"frappe.client.get_value":                                           {},
	"frappe.client.get_single_value":                                    {},
	"frappe.desk.search.search_link":                                    {},
	"frappe.desk.search.search_widget":                                  {},
	"frappe.desk.query_report.run":                                      {},
	"frappe.desk.reportview.get":                                        {},
	"frappe.desk.reportview.get_count":                                  {},
	"frappe.www.printview.get_html_and_style":                           {},
	"frappe.desk.form.load.getdoc":                                      {},
	"frappe.desk.form.load.getdoctype":                                  {},
	"frappe.core.page.permission_manager.permission_manager.get_permissions": {},
	"frappe.model.utils.user_settings.get":                              {},
	"frappe.desk.desktop.get_workspace_sidebar_items":                   {},
	"frappe.translate.get_all_translations":                             {},
	"erpnext.accounts.utils.get_balance_on":                             {},
	"erpnext.stock.get_item_details.get_bin_details":                    {},
	"erpnext.stock.get_item_details.get_item_details":                   {},
	"erpnext.manufacturing.doctype.work_order.work_order.make_stock_entry": {},
	"erpnext.selling.doctype.sales_order.sales_order.make_sales_invoice":   {},
	"erpnext.selling.doctype.sales_order.sales_order.make_delivery_note":   {},
	"erpnext.buying.doctype.purchase_order.purchase_order.make_purchase_invoice": {},
	"erpnext.buying.doctype.purchase_order.purchase_order.make_purchase_receipt": {},
	"erpnext.accounts.doctype.sales_invoice.sales_invoice.make_delivery_note":    {},
}

var managedHeaders = map[string]struct{}{
	"authorization":       {},
	"proxy-authorization": {},
	"cookie":              {},
	"host":                {},
	"x-frappe-site-name":  {},
	"content-length":      {},
	"transfer-encoding":   {},
}

var validHTTPMethods = map[string]struct{}{
	"GET": {}, "POST": {}, "PUT": {}, "PATCH": {}, "DELETE": {}, "HEAD": {}, "OPTIONS": {},
}

// Canonical encodes any JSON-compatible value into compact, sorted-key UTF-8 JSON without HTML escaping.
// Rejects NaN and Infinity to match Python json.dumps(..., allow_nan=False).
func Canonical(v any) ([]byte, error) {
	if err := checkNoNaN(v); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func checkNoNaN(v any) error {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Errorf("non-JSON float constant: %v", x)
		}
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return fmt.Errorf("non-JSON float constant: %v", x)
		}
	case []any:
		for _, item := range x {
			if err := checkNoNaN(item); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, val := range x {
			if err := checkNoNaN(val); err != nil {
				return err
			}
		}
	}
	return nil
}

// Digest returns lowercase SHA-256 hex digest of data.
func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Pointer resolves an RFC 6901 JSON Pointer with optional array slicing (e.g. "/data[0:50]", "/items/0").
func Pointer(doc any, path string) (any, error) {
	if path == "" {
		return doc, nil
	}
	if !strings.HasPrefix(path, "/") {
		return nil, errors.New("use an RFC 6901 JSON pointer starting with / (e.g. '/items' or '/data[0:50]')")
	}
	cur := doc
	parts := strings.Split(path[1:], "/")
	for _, rawPart := range parts {
		keyPart, sliceExpr, hasSlice, err := splitSliceSuffix(rawPart)
		if err != nil {
			return nil, err
		}
		if keyPart != "" || !hasSlice {
			token := unescapePointerToken(keyPart)
			cur, err = stepPointer(cur, token)
			if err != nil {
				return nil, err
			}
		}
		if hasSlice {
			cur, err = applyArraySlice(cur, sliceExpr)
			if err != nil {
				return nil, err
			}
		}
	}
	return cur, nil
}

// SetPointer sets a value inside a decoded JSON document at an RFC 6901 pointer.
func SetPointer(doc any, path string, val any) error {
	if !strings.HasPrefix(path, "/") || path == "/" {
		return errors.New("binding target must be a non-root RFC 6901 JSON pointer starting with /")
	}
	tokens := strings.Split(path[1:], "/")
	cur := doc
	for _, raw := range tokens[:len(tokens)-1] {
		var err error
		cur, err = stepPointer(cur, unescapePointerToken(raw))
		if err != nil {
			return err
		}
	}
	last := unescapePointerToken(tokens[len(tokens)-1])
	switch container := cur.(type) {
	case map[string]any:
		container[last] = val
		return nil
	case []any:
		idx, err := strconv.Atoi(last)
		if err != nil || idx < 0 || idx >= len(container) {
			return fmt.Errorf("array index %q out of range", last)
		}
		container[idx] = val
		return nil
	default:
		return fmt.Errorf("cannot assign pointer %q on non-container", path)
	}
}

func unescapePointerToken(token string) string {
	token = strings.ReplaceAll(token, "~1", "/")
	token = strings.ReplaceAll(token, "~0", "~")
	return token
}

func stepPointer(cur any, token string) (any, error) {
	switch container := cur.(type) {
	case map[string]any:
		val, ok := container[token]
		if !ok {
			return nil, fmt.Errorf("JSON pointer key %q not found", token)
		}
		return val, nil
	case []any:
		idx, err := strconv.Atoi(token)
		if err != nil || idx < 0 || idx >= len(container) {
			return nil, fmt.Errorf("JSON pointer array index %q out of range", token)
		}
		return container[idx], nil
	default:
		return nil, fmt.Errorf("cannot traverse %q into scalar value", token)
	}
}

func splitSliceSuffix(segment string) (keyPart, sliceExpr string, hasSlice bool, err error) {
	open := strings.IndexByte(segment, '[')
	if open < 0 {
		return segment, "", false, nil
	}
	if !strings.HasSuffix(segment, "]") {
		return "", "", false, fmt.Errorf("malformed slice expression in %q", segment)
	}
	return segment[:open], segment[open+1 : len(segment)-1], true, nil
}

func applyArraySlice(cur any, expr string) (any, error) {
	arr, ok := cur.([]any)
	if !ok {
		return nil, fmt.Errorf("cannot slice [%s] on non-array value", expr)
	}
	startStr, endStr, hasColon := strings.Cut(expr, ":")
	if !hasColon {
		idx, err := strconv.Atoi(strings.TrimSpace(expr))
		if err != nil {
			return nil, fmt.Errorf("invalid array index [%s]", expr)
		}
		if idx < 0 {
			idx += len(arr)
		}
		if idx < 0 || idx >= len(arr) {
			return nil, fmt.Errorf("array index [%s] out of range (len=%d)", expr, len(arr))
		}
		return arr[idx], nil
	}
	n := len(arr)
	start := 0
	end := n
	if s := strings.TrimSpace(startStr); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil {
			return nil, fmt.Errorf("invalid slice start %q", s)
		}
		if v < 0 {
			v += n
		}
		if v < 0 {
			v = 0
		}
		if v > n {
			v = n
		}
		start = v
	}
	if e := strings.TrimSpace(endStr); e != "" {
		v, err := strconv.Atoi(e)
		if err != nil {
			return nil, fmt.Errorf("invalid slice end %q", e)
		}
		if v < 0 {
			v += n
		}
		if v < 0 {
			v = 0
		}
		if v > n {
			v = n
		}
		end = v
	}
	if end < start {
		end = start
	}
	out := make([]any, end-start)
	copy(out, arr[start:end])
	return out, nil
}

// QueryPair represents one key/value query parameter (preserving repeated keys).
type QueryPair struct {
	Key   string
	Value string
}

// QueryParams accepts either a JSON object {"k": v} or a JSON array of pairs [["k", v], ...].
type QueryParams struct {
	Pairs []QueryPair
	AsMap map[string]any // retained if originally object
}

func (q *QueryParams) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '{' {
		var m map[string]any
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return err
		}
		q.AsMap = m
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sortStrings(keys)
		for _, k := range keys {
			q.Pairs = append(q.Pairs, QueryPair{Key: k, Value: stringifyParam(m[k])})
		}
		return nil
	}
	if trimmed[0] == '[' {
		var raw [][]any
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return fmt.Errorf("params list must be [[key, value], ...]: %w", err)
		}
		for _, pair := range raw {
			if len(pair) != 2 {
				return errors.New("each params tuple must have exactly 2 elements [key, value]")
			}
			k, ok := pair[0].(string)
			if !ok {
				return errors.New("params tuple key must be a string")
			}
			q.Pairs = append(q.Pairs, QueryPair{Key: k, Value: stringifyParam(pair[1])})
		}
		return nil
	}
	return errors.New("params must be a JSON object or array of [key, value] pairs")
}

func (q QueryParams) MarshalJSON() ([]byte, error) {
	if len(q.Pairs) == 0 && len(q.AsMap) == 0 {
		return []byte("null"), nil
	}
	if q.AsMap != nil {
		return Canonical(q.AsMap)
	}
	arr := make([][2]string, len(q.Pairs))
	for i, p := range q.Pairs {
		arr[i] = [2]string{p.Key, p.Value}
	}
	return Canonical(arr)
}

func (q *QueryParams) HasKey(keys ...string) bool {
	if q == nil {
		return false
	}
	for _, p := range q.Pairs {
		for _, want := range keys {
			if p.Key == want {
				return true
			}
		}
	}
	return false
}

func (q *QueryParams) URLValues() url.Values {
	vals := url.Values{}
	if q == nil {
		return vals
	}
	for _, p := range q.Pairs {
		vals.Add(p.Key, p.Value)
	}
	return vals
}

func stringifyParam(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		b, err := Canonical(x)
		if err != nil {
			return fmt.Sprintf("%v", x)
		}
		return string(b)
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

// FilePart describes one multipart file attachment sourced from a finalized artifact.
type FilePart struct {
	Field       string `json:"field,omitempty"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
	ArtifactID  string `json:"artifact_id"`
}

// ResultBinding binds a JSON pointer in a later step to a previous step's response pointer.
type ResultBinding struct {
	Step    int    `json:"step"`
	Pointer string `json:"pointer"`
}

// RequestSpec is a lossless, self-contained description of one same-origin HTTP request.
type RequestSpec struct {
	Method           string                   `json:"method"`
	Path             string                   `json:"path"`
	Params           *QueryParams             `json:"params,omitempty"`
	Headers          map[string]string        `json:"headers,omitempty"`
	JSONBody         any                      `json:"json_body,omitempty"`
	JSONProvided     bool                     `json:"json_provided,omitempty"`
	JSONArtifactID   string                   `json:"json_artifact_id,omitempty"`
	BodyBase64       *string                  `json:"body_base64,omitempty"`
	BodyArtifactID   string                   `json:"body_artifact_id,omitempty"`
	Form             map[string]any           `json:"form,omitempty"`
	Files            []FilePart               `json:"files,omitempty"`
	ExpectedLengths  map[string]int           `json:"expected_lengths,omitempty"`
	ExpectedModified string                   `json:"expected_modified,omitempty"`
	Bindings         map[string]ResultBinding `json:"bindings,omitempty"`
	FieldArtifacts   map[string]string        `json:"field_artifacts,omitempty"`
	FieldHashes      map[string]string        `json:"field_hashes,omitempty"` // populated by engine for SHA-256 readback verification
}

// DecodeRequestSpec strictly decodes a RequestSpec JSON object, rejecting unknown fields
// (e.g. an agent attempting to supply "risk": "read") and tracking explicit json_body: null.
func DecodeRequestSpec(raw []byte) (RequestSpec, error) {
	var keyProbe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keyProbe); err != nil {
		return RequestSpec{}, fmt.Errorf("invalid request JSON: %w", err)
	}
	_, hasJSONBody := keyProbe["json_body"]

	var spec RequestSpec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return RequestSpec{}, fmt.Errorf("invalid request specification: %w", err)
	}
	if hasJSONBody {
		spec.JSONProvided = true
	}
	if err := spec.Validate(); err != nil {
		return RequestSpec{}, err
	}
	return spec, nil
}

// Validate enforces all transport, same-origin, header, body-encoding and completeness invariants.
func (s *RequestSpec) Validate() error {
	if _, ok := validHTTPMethods[s.Method]; !ok {
		return fmt.Errorf("unsupported HTTP method %q", s.Method)
	}
	if err := validatePath(s.Path); err != nil {
		return err
	}
	for k, v := range s.Headers {
		if _, blocked := managedHeaders[strings.ToLower(k)]; blocked {
			return fmt.Errorf("header %q is managed by the configured connection", k)
		}
		if strings.ContainsAny(k+v, "\r\n\x00") {
			return errors.New("invalid header characters")
		}
	}
	if s.JSONBody != nil {
		s.JSONProvided = true
	}
	bodyCount := 0
	if s.JSONProvided {
		bodyCount++
	}
	if s.JSONArtifactID != "" {
		bodyCount++
	}
	if s.BodyBase64 != nil {
		bodyCount++
	}
	if s.BodyArtifactID != "" {
		bodyCount++
	}
	if s.Form != nil || len(s.Files) > 0 {
		bodyCount++
	}
	if bodyCount > 1 {
		return errors.New("specify only one body encoding")
	}
	if s.BodyBase64 != nil {
		if _, err := base64.StdEncoding.DecodeString(*s.BodyBase64); err != nil {
			return fmt.Errorf("invalid body_base64: %w", err)
		}
	}
	for i := range s.Files {
		if s.Files[i].Field == "" {
			s.Files[i].Field = "file"
		}
		if s.Files[i].ContentType == "" {
			s.Files[i].ContentType = "application/octet-stream"
		}
		if s.Files[i].Filename == "" || s.Files[i].ArtifactID == "" {
			return errors.New("each file part requires filename and artifact_id")
		}
	}
	for ptr, count := range s.ExpectedLengths {
		if !strings.HasPrefix(ptr, "/") {
			return fmt.Errorf("expected_lengths key %q must be an RFC 6901 JSON pointer starting with / (e.g. '/items')", ptr)
		}
		if count < 0 {
			return fmt.Errorf("expected_lengths[%q] must be a non-negative integer", ptr)
		}
	}
	for target, b := range s.Bindings {
		if !strings.HasPrefix(target, "/") || b.Step < 0 || !strings.HasPrefix(b.Pointer, "/") {
			return errors.New("invalid result binding: pointers must start with / and step >= 0")
		}
	}
	if _, err := Canonical(s); err != nil {
		return err
	}
	return nil
}

func validatePath(path string) error {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return errors.New("path must start with / and stay on the configured ERPNext origin")
	}
	if strings.ContainsAny(path, "\r\n\x00\\") {
		return errors.New("invalid request path")
	}
	parsed, err := url.Parse(path)
	if err != nil {
		return errors.New("invalid request path")
	}
	if parsed.Host != "" || parsed.Scheme != "" {
		return errors.New("path must start with / and stay on the configured ERPNext origin")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("use params for query parameters; fragments are not supported")
	}
	decoded := path
	for i := 0; i < 4; i++ {
		next, err := url.PathUnescape(decoded)
		if err != nil {
			break
		}
		decoded = next
	}
	if strings.ContainsAny(decoded, "\\\r\n\x00") || strings.HasPrefix(decoded, "//") {
		return errors.New("invalid request path")
	}
	for _, seg := range strings.Split(decoded, "/") {
		if seg == "." || seg == ".." {
			return errors.New("path traversal is not supported")
		}
	}
	return nil
}

// DocumentTarget extracts (doctype, name) from Frappe REST v1/v2 document paths.
func DocumentTarget(path string) (doctype string, name string) {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return "", ""
	}
	parts := strings.Split(trimmed, "/")
	offset := 0
	if len(parts) >= 2 && parts[0] == "api" && parts[1] == "resource" {
		offset = 2
	} else if len(parts) >= 3 && parts[0] == "api" && ((parts[1] == "v1" && parts[2] == "resource") || (parts[1] == "v2" && parts[2] == "document")) {
		offset = 3
	}
	if offset > 0 && (len(parts) == offset+1 || len(parts) == offset+2) {
		dt, _ := url.PathUnescape(parts[offset])
		var docName string
		if len(parts) > offset+1 {
			docName, _ = url.PathUnescape(parts[offset+1])
		}
		return dt, docName
	}
	return "", ""
}

// Risk describes MCP-computed operation risk (never supplied by an agent).
type Risk struct {
	Level   string `json:"level"` // "read" | "write" | "sensitive"
	Reason  string `json:"reason"`
	DocType string `json:"doctype,omitempty"`
	Name    string `json:"name,omitempty"`
}

// RiskOf computes deterministic risk classification for a RequestSpec.
func RiskOf(spec RequestSpec) Risk {
	verb := spec.Method
	path := spec.Path

	if spec.Params.HasKey("cmd", "run_method") {
		return Risk{Level: "sensitive", Reason: "Dispatch override requires review"}
	}
	if bodyMap, ok := spec.JSONBody.(map[string]any); ok {
		if _, ok1 := bodyMap["cmd"]; ok1 {
			return Risk{Level: "sensitive", Reason: "Dispatch override requires review"}
		}
		if _, ok2 := bodyMap["run_method"]; ok2 {
			return Risk{Level: "sensitive", Reason: "Dispatch override requires review"}
		}
	}
	if spec.Form != nil {
		if _, ok1 := spec.Form["cmd"]; ok1 {
			return Risk{Level: "sensitive", Reason: "Dispatch override requires review"}
		}
		if _, ok2 := spec.Form["run_method"]; ok2 {
			return Risk{Level: "sensitive", Reason: "Dispatch override requires review"}
		}
	}
	if len(spec.Bindings) > 0 {
		return Risk{Level: "sensitive", Reason: "Request depends on a previous response"}
	}

	parts := strings.Split(strings.Trim(path, "/"), "/")
	if verb == "GET" || verb == "HEAD" || verb == "OPTIONS" {
		if strings.HasPrefix(path, "/files/") || strings.HasPrefix(path, "/private/files/") ||
			(len(parts) == 5 && parts[0] == "api" && parts[1] == "v2" && parts[2] == "doctype" && (parts[4] == "meta" || parts[4] == "count")) ||
			(len(parts) == 6 && parts[0] == "api" && parts[1] == "v2" && parts[2] == "document" && parts[5] == "copy") {
			return Risk{Level: "read", Reason: "Native metadata/copy/file read"}
		}
	}

	dt, name := DocumentTarget(path)
	if dt != "" {
		if verb == "GET" || verb == "HEAD" || verb == "OPTIONS" {
			return Risk{Level: "read", Reason: "Document read", DocType: dt, Name: name}
		}
		var reasons []string
		if verb == "DELETE" {
			reasons = append(reasons, "Document deletion")
		}
		if _, sensitive := SensitiveDocTypes[strings.ToLower(dt)]; sensitive {
			reasons = append(reasons, "System, permission or ledger data")
		}
		if bodyMap, ok := spec.JSONBody.(map[string]any); ok {
			if bodyDT, ok := bodyMap["doctype"].(string); ok && bodyDT != "" && bodyDT != dt {
				reasons = append(reasons, "Body identity differs from route identity")
			}
			if name != "" {
				if bodyName, ok := bodyMap["name"].(string); ok && bodyName != "" && bodyName != name {
					reasons = append(reasons, "Body identity differs from route identity")
				}
			}
			if ds, ok := bodyMap["docstatus"]; ok && isTruthyNonZero(ds) {
				reasons = append(reasons, "Submitted document or workflow change")
			} else if ws, ok := bodyMap["workflow_state"]; ok && isTruthyNonZero(ws) {
				reasons = append(reasons, "Submitted document or workflow change")
			}
			if name != "" {
				for _, val := range bodyMap {
					if _, isList := val.([]any); isList {
						reasons = append(reasons, "Child-table replacement")
						break
					}
				}
			}
		} else if verb != "DELETE" {
			reasons = append(reasons, "Body semantics are not inspectable as JSON")
		}
		if len(reasons) > 0 {
			return Risk{
				Level:   "sensitive",
				Reason:  strings.Join(reasons, "; "),
				DocType: dt,
				Name:    name,
			}
		}
		return Risk{Level: "write", Reason: "Document mutation", DocType: dt, Name: name}
	}

	if _, method, ok := strings.Cut(path, "/method/"); ok {
		if _, isRead := ReadMethods[method]; isRead {
			return Risk{Level: "read", Reason: "Known read method"}
		}
	}
	return Risk{Level: "sensitive", Reason: "RPC/route side effects require review"}
}

func isTruthyNonZero(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != "" && x != "0"
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	default:
		return true
	}
}

// ResourcePath constructs a URL-escaped Frappe v1 resource path.
func ResourcePath(doctype, name string) string {
	base := "/api/resource/" + url.PathEscape(doctype)
	if name != "" {
		return base + "/" + url.PathEscape(name)
	}
	return base
}

// CloneSpec deep-copies a RequestSpec via JSON round-trip.
func CloneSpec(spec RequestSpec) (RequestSpec, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return RequestSpec{}, err
	}
	var out RequestSpec
	if err := json.Unmarshal(raw, &out); err != nil {
		return RequestSpec{}, err
	}
	return out, nil
}
