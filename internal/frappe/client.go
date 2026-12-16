package frappe

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/requests"
	"github.com/Cec1c/ERPNext-MCP/internal/state"
)

// Client wraps a persistent keep-alive HTTP client bound to one ERPNext target identity.
type Client struct {
	settings config.Settings
	http     *http.Client
	enricher TriageEnricher
}

// ClientPool reuses persistent keep-alive HTTP Clients per target Identity (rebuilt only if Identity changes).
type ClientPool struct {
	mu       sync.RWMutex
	clients  map[string]*Client
	enricher TriageEnricher
}

func NewClientPool() *ClientPool {
	return &ClientPool{clients: make(map[string]*Client)}
}

// SetTriageEnricher registers an optional callback (typically from internal/schema) to enrich 403 errors.
func (p *ClientPool) SetTriageEnricher(fn TriageEnricher) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.enricher = fn
	for _, c := range p.clients {
		c.enricher = fn
	}
}

// For returns a persistent keep-alive Client for settings, creating one only when Identity changes.
func (p *ClientPool) For(settings config.Settings) *Client {
	id := settings.Identity()
	p.mu.RLock()
	if c, ok := p.clients[id]; ok {
		p.mu.RUnlock()
		return c
	}
	p.mu.RUnlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[id]; ok {
		return c
	}
	c := NewClient(settings)
	c.enricher = p.enricher
	p.clients[id] = c
	return c
}

// Close closes idle connections on all pooled clients.
func (p *ClientPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, c := range p.clients {
		c.Close()
		delete(p.clients, id)
	}
}

// NewClient constructs a Client with tuned HTTP keep-alive connection pooling and no credential-leaking redirects.
func NewClient(settings config.Settings) *Client {
	tr := &http.Transport{
		MaxIdleConns:        settings.MaxConnections,
		MaxIdleConnsPerHost: settings.MaxKeepaliveConnections,
		MaxConnsPerHost:     settings.MaxConnections,
		IdleConnTimeout:     settings.KeepaliveExpiry,
		ForceAttemptHTTP2:   true,
	}
	return NewClientWithHTTP(settings, &http.Client{
		Transport: tr,
		Timeout:   settings.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	})
}

// NewClientWithHTTP constructs a Client with a custom *http.Client (useful for unit tests).
func NewClientWithHTTP(settings config.Settings, httpClient *http.Client) *Client {
	hc := *httpClient
	if hc.CheckRedirect == nil {
		hc.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return &Client{
		settings: settings,
		http:     &hc,
	}
}

// SetTriageEnricher sets a 403 triage enricher directly on this client.
func (c *Client) SetTriageEnricher(fn TriageEnricher) {
	c.enricher = fn
}

// Settings returns the immutable Settings bound to this client.
func (c *Client) Settings() config.Settings {
	return c.settings
}

// Close releases idle keep-alive connections.
func (c *Client) Close() {
	if c.http != nil {
		c.http.CloseIdleConnections()
	}
}

func (c *Client) applyManagedHeaders(req *http.Request) {
	req.Header.Set("Authorization", c.settings.AuthHeader())
	req.Header.Set("Accept", "application/json")
	if c.settings.Site != "" {
		req.Header.Set("X-Frappe-Site-Name", c.settings.Site)
	}
}

func (c *Client) buildURL(path string, params *requests.QueryParams) string {
	full := c.settings.ERPNextURL + path
	if params != nil && len(params.Pairs) > 0 {
		q := params.URLValues().Encode()
		if q != "" {
			full += "?" + q
		}
	}
	return full
}

// Send executes one exact prepared RequestSpec, preserves status/headers/body, stores complete body
// as an ephemeral artifact, and unwraps Frappe errors + 403 triage consistently even on large bodies.
func (c *Client) Send(ctx context.Context, spec requests.RequestSpec, store *state.Store) (map[string]any, error) {
	var bodyReader io.Reader
	extraContentType := ""

	switch {
	case spec.JSONProvided || spec.JSONBody != nil:
		rawJSON, err := requests.Canonical(spec.JSONBody)
		if err != nil {
			return nil, fmt.Errorf("encode json_body: %w", err)
		}
		bodyReader = bytes.NewReader(rawJSON)
		extraContentType = "application/json"

	case spec.BodyBase64 != nil:
		raw, err := base64.StdEncoding.DecodeString(*spec.BodyBase64)
		if err != nil {
			return nil, fmt.Errorf("decode body_base64: %w", err)
		}
		bodyReader = bytes.NewReader(raw)

	case len(spec.Files) > 0:
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for k, v := range spec.Form {
			if err := mw.WriteField(k, stringifyAny(v)); err != nil {
				return nil, fmt.Errorf("write multipart form field %q: %w", k, err)
			}
		}
		for _, fp := range spec.Files {
			data, _, err := store.Get(c.settings, fp.ArtifactID)
			if err != nil {
				return nil, fmt.Errorf("read file artifact %q: %w", fp.ArtifactID, err)
			}
			hdr := make(textproto.MIMEHeader)
			hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, fp.Field, fp.Filename))
			hdr.Set("Content-Type", fp.ContentType)
			part, err := mw.CreatePart(hdr)
			if err != nil {
				return nil, err
			}
			if _, err := part.Write(data); err != nil {
				return nil, err
			}
		}
		if err := mw.Close(); err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(buf.Bytes())
		extraContentType = mw.FormDataContentType()

	case spec.Form != nil:
		formVals := url.Values{}
		for k, v := range spec.Form {
			formVals.Set(k, stringifyAny(v))
		}
		bodyReader = strings.NewReader(formVals.Encode())
		extraContentType = "application/x-www-form-urlencoded"
	}

	reqURL := c.buildURL(spec.Path, spec.Params)
	httpReq, err := http.NewRequestWithContext(ctx, spec.Method, reqURL, bodyReader)
	if err != nil {
		return nil, err
	}
	c.applyManagedHeaders(httpReq)
	hasCustomCT := false
	for k, v := range spec.Headers {
		if strings.EqualFold(k, "Content-Type") {
			hasCustomCT = true
		}
		httpReq.Header.Set(k, v)
	}
	if extraContentType != "" && !hasCustomCT {
		httpReq.Header.Set("Content-Type", extraContentType)
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Read bounded by MaxArtifactBytes (+1 sentinel byte to detect overflow).
	limit := int64(c.settings.MaxArtifactBytes) + 1
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, err
	}
	if len(raw) > c.settings.MaxArtifactBytes {
		return nil, &ERPNextError{
			Message:    "Response exceeds configured complete-artifact limit",
			StatusCode: resp.StatusCode,
		}
	}

	mimeType := resp.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	artifact, err := store.PutEphemeral(c.settings, raw, mimeType)
	if err != nil {
		return nil, err
	}

	headers := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		if strings.EqualFold(k, "Set-Cookie") {
			continue
		}
		headers[strings.ToLower(k)] = strings.Join(vals, ", ")
	}

	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	result := map[string]any{
		"ok":                      ok,
		"http_status":             resp.StatusCode,
		"headers":                 headers,
		"body":                    artifact,
		"transport_complete":      true,
		"transaction_rolled_back": nil,
		"target":                  c.settings.ERPNextURL,
	}
	if c.settings.Site != "" {
		result["site"] = c.settings.Site
	}
	if c.settings.EnvLabel != "" {
		result["env_label"] = c.settings.EnvLabel
	}

	var decoded any
	jsonDecoded := false
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &decoded); err == nil {
			jsonDecoded = true
		}
	}

	switch {
	case jsonDecoded:
		result["body_format"] = "json"
	case strings.HasPrefix(strings.ToLower(mimeType), "text/"):
		result["body_format"] = "text"
	default:
		result["body_format"] = "binary"
	}

	var payloadMap map[string]any
	if jsonDecoded {
		if pm, isMap := decoded.(map[string]any); isMap {
			payloadMap = pm
			if _, hasExc := pm["exception"]; hasExc {
				ok = false
				result["ok"] = false
			}
			if _, hasExcType := pm["exc_type"]; hasExcType {
				ok = false
				result["ok"] = false
			}
		}
		if len(raw) <= c.settings.InlineResultBytes {
			result["data"] = decoded
		}
	} else if strings.HasPrefix(strings.ToLower(mimeType), "text/") && len(raw) <= c.settings.InlineResultBytes {
		if utf8.Valid(raw) {
			result["text"] = string(raw)
		} else {
			result["text"] = strings.ToValidUTF8(string(raw), "\uFFFD")
		}
	}

	// Unified error unwrapping + 403 semantic triage on EVERY failed Send() regardless of body size!
	if !ok {
		var errObj *ERPNextError
		if payloadMap != nil {
			errObj = BuildPayloadError(payloadMap, resp.StatusCode)
		} else {
			errObj = BuildRawError(raw, resp.StatusCode)
		}
		if resp.StatusCode == 403 {
			dt, name := requests.DocumentTarget(spec.Path)
			hasParent := spec.Params.HasKey("parent")
			if bodyMap, ok := spec.JSONBody.(map[string]any); ok {
				if dt == "" {
					dt, _ = bodyMap["doctype"].(string)
				}
				if _, ok := bodyMap["parent"]; ok {
					hasParent = true
				}
			}
			Triage403(ctx, c, errObj, TriageContext{
				Method:    spec.Method,
				Path:      spec.Path,
				DocType:   dt,
				Name:      name,
				HasParent: hasParent,
			}, c.enricher)
		}
		result["error_summary"] = errObj.Message
		result["exception_type"] = nilIfEmptyStr(errObj.ExcType)
		result["errors"] = errObj.FatalMessages()
		result["warnings"] = errObj.Warnings()
		result["server_messages"] = nonNilSlice(errObj.ServerMessages)
		if errObj.ErrorKind != "" {
			result["error_kind"] = errObj.ErrorKind
		}
		if errObj.Hint != "" {
			result["hint"] = errObj.Hint
		}
		if len(errObj.Candidates) > 0 {
			result["candidates"] = errObj.Candidates
		}
		if len(errObj.EffectivePermissions) > 0 {
			result["effective_permissions"] = errObj.EffectivePermissions
		}
	}

	return result, nil
}

// Request performs a JSON HTTP call and raises a decoded *ERPNextError (including 403 triage) on failure.
func (c *Client) Request(ctx context.Context, method, path string, params *requests.QueryParams, jsonBody any) (map[string]any, error) {
	return c.requestInternal(ctx, method, path, params, jsonBody, true)
}

// RequestRawNoTriage performs a JSON HTTP call without triggering recursive 403 triage enrichment.
func (c *Client) RequestRawNoTriage(ctx context.Context, method, path string, params *requests.QueryParams, jsonBody any) (map[string]any, error) {
	return c.requestInternal(ctx, method, path, params, jsonBody, false)
}

func (c *Client) requestInternal(ctx context.Context, method, path string, params *requests.QueryParams, jsonBody any, runTriage bool) (map[string]any, error) {
	var bodyReader io.Reader
	if jsonBody != nil {
		encoded, err := requests.Canonical(jsonBody)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, c.buildURL(path, params), bodyReader)
	if err != nil {
		return nil, err
	}
	c.applyManagedHeaders(httpReq)
	if jsonBody != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	limit := int64(c.settings.MaxArtifactBytes) + 1
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, err
	}
	if len(raw) > c.settings.MaxArtifactBytes {
		return nil, &ERPNextError{
			Message:    "Response exceeds configured complete-artifact limit",
			StatusCode: resp.StatusCode,
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errObj := BuildRawError(raw, resp.StatusCode)
		if runTriage && resp.StatusCode == 403 {
			dt, name := requests.DocumentTarget(path)
			hasParent := params.HasKey("parent")
			if bodyMap, ok := jsonBody.(map[string]any); ok {
				if dt == "" {
					dt, _ = bodyMap["doctype"].(string)
				}
				if _, ok := bodyMap["parent"]; ok {
					hasParent = true
				}
			}
			Triage403(ctx, c, errObj, TriageContext{
				Method:    method,
				Path:      path,
				DocType:   dt,
				Name:      name,
				HasParent: hasParent,
			}, c.enricher)
		}
		return nil, errObj
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		snippet := string(raw)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return nil, &ERPNextError{
			Message:    fmt.Sprintf("ERPNext returned non-JSON response: %s", snippet),
			StatusCode: resp.StatusCode,
		}
	}
	if _, hasExc := payload["exception"]; hasExc {
		return nil, BuildPayloadError(payload, resp.StatusCode)
	}
	if _, hasExcType := payload["exc_type"]; hasExcType {
		return nil, BuildPayloadError(payload, resp.StatusCode)
	}
	return payload, nil
}

// CallMethod invokes a Frappe RPC endpoint via POST.
func (c *Client) CallMethod(ctx context.Context, methodName string, args map[string]any) (map[string]any, error) {
	if args == nil {
		args = map[string]any{}
	}
	return c.Request(ctx, "POST", "/api/method/"+methodName, nil, args)
}

// CallMethodGET invokes a Frappe RPC endpoint via GET with query parameters.
func (c *Client) CallMethodGET(ctx context.Context, methodName string, params map[string]any) (map[string]any, error) {
	return c.Request(ctx, "GET", "/api/method/"+methodName, mapToQueryParams(params), nil)
}

func (c *Client) GetLoggedUser(ctx context.Context) (string, error) {
	payload, err := c.CallMethod(ctx, "frappe.auth.get_logged_user", nil)
	if err != nil {
		return "", err
	}
	return stringField(payload, "message"), nil
}

func (c *Client) GetVersions(ctx context.Context) (map[string]any, error) {
	payload, err := c.CallMethod(ctx, "frappe.utils.change_log.get_versions", nil)
	if err != nil {
		return nil, err
	}
	if m, ok := payload["message"].(map[string]any); ok {
		return m, nil
	}
	return map[string]any{}, nil
}

// GetDoc fetches a complete document via /api/resource/{doctype}/{name}.
func (c *Client) GetDoc(ctx context.Context, doctype, name string) (map[string]any, error) {
	payload, err := c.Request(ctx, "GET", requests.ResourcePath(doctype, name), nil, nil)
	if err != nil {
		return nil, err
	}
	if m, ok := payload["data"].(map[string]any); ok {
		return m, nil
	}
	return map[string]any{}, nil
}

// DocExists checks whether a document exists using frappe.client.get_value.
func (c *Client) DocExists(ctx context.Context, doctype, name string) (bool, error) {
	payload, err := c.CallMethod(ctx, "frappe.client.get_value", map[string]any{
		"doctype":   doctype,
		"fieldname": "name",
		"filters":   map[string]any{"name": name},
	})
	if err != nil {
		return false, err
	}
	msg := payload["message"]
	if msg == nil {
		return false, nil
	}
	if m, ok := msg.(map[string]any); ok {
		return len(m) > 0, nil
	}
	return true, nil
}

// ListOptions configures ListDocs (including child-table parent and group_by support).
type ListOptions struct {
	DocType   string
	Parent    string
	Fields    []any
	Filters   any
	OrFilters any
	GroupBy   string
	OrderBy   string
	Limit     int
	Offset    int
}

// ListDocs queries documents. Automatically routes to frappe.client.get_list when Parent or GroupBy is set.
func (c *Client) ListDocs(ctx context.Context, opts ListOptions) ([]map[string]any, error) {
	if opts.Limit < 1 || opts.Offset < 0 {
		return nil, errors.New("limit must be positive and offset non-negative")
	}
	if opts.Parent != "" || opts.GroupBy != "" {
		args := map[string]any{
			"doctype":           opts.DocType,
			"limit_page_length": opts.Limit,
			"limit_start":       opts.Offset,
		}
		if opts.Parent != "" {
			args["parent"] = opts.Parent
		}
		if len(opts.Fields) > 0 {
			args["fields"] = opts.Fields
		}
		if opts.Filters != nil {
			args["filters"] = opts.Filters
		}
		if opts.OrFilters != nil {
			args["or_filters"] = opts.OrFilters
		}
		if opts.GroupBy != "" {
			args["group_by"] = opts.GroupBy
		}
		if opts.OrderBy != "" {
			args["order_by"] = opts.OrderBy
		}
		payload, err := c.CallMethod(ctx, "frappe.client.get_list", args)
		if err != nil {
			return nil, err
		}
		return toMapSlice(payload["message"]), nil
	}

	params := map[string]any{
		"limit_page_length": opts.Limit,
		"limit_start":       opts.Offset,
	}
	if len(opts.Fields) > 0 {
		b, _ := requests.Canonical(opts.Fields)
		params["fields"] = string(b)
	}
	if opts.Filters != nil {
		b, _ := requests.Canonical(opts.Filters)
		params["filters"] = string(b)
	}
	if opts.OrFilters != nil {
		b, _ := requests.Canonical(opts.OrFilters)
		params["or_filters"] = string(b)
	}
	if opts.OrderBy != "" {
		params["order_by"] = opts.OrderBy
	}
	payload, err := c.Request(ctx, "GET", requests.ResourcePath(opts.DocType, ""), mapToQueryParams(params), nil)
	if err != nil {
		return nil, err
	}
	return toMapSlice(payload["data"]), nil
}

// GetCount fetches exact record count via frappe.client.get_count (supports parent & filters).
func (c *Client) GetCount(ctx context.Context, doctype string, filters any, parent string) (int, error) {
	if parent != "" {
		// Frappe 16 requires dict aggregate syntax ({"COUNT": "name", "as": "total"}).
		// Fall back to legacy string SQL syntax only if an older server rejects dict syntax.
		args := map[string]any{
			"doctype": doctype,
			"parent":  parent,
			"fields":  []any{map[string]any{"COUNT": "name", "as": "total"}},
		}
		if filters != nil {
			args["filters"] = filters
		}
		payload, err := c.CallMethod(ctx, "frappe.client.get_list", args)
		if err != nil {
			legacyArgs := map[string]any{
				"doctype": doctype,
				"parent":  parent,
				"fields":  []any{"count(name) as total"},
			}
			if filters != nil {
				legacyArgs["filters"] = filters
			}
			if legacyPayload, err2 := c.CallMethod(ctx, "frappe.client.get_list", legacyArgs); err2 == nil {
				payload = legacyPayload
				err = nil
			}
		}
		if err != nil {
			return 0, err
		}
		rows := toMapSlice(payload["message"])
		if len(rows) == 0 {
			return 0, nil
		}
		return toInt(rows[0]["total"]), nil
	}

	params := map[string]any{"doctype": doctype}
	if filters != nil {
		b, _ := requests.Canonical(filters)
		params["filters"] = string(b)
	}
	payload, err := c.Request(ctx, "GET", "/api/method/frappe.client.get_count", mapToQueryParams(params), nil)
	if err != nil {
		return 0, err
	}
	return toInt(payload["message"]), nil
}

// RunReport executes a Frappe Query Report.
func (c *Client) RunReport(ctx context.Context, reportName string, filters map[string]any) (map[string]any, error) {
	if filters == nil {
		filters = map[string]any{}
	}
	encodedFilters, _ := requests.Canonical(filters)
	params := map[string]any{
		"report_name":            reportName,
		"filters":                string(encodedFilters),
		"ignore_prepared_report": 1,
	}
	payload, err := c.Request(ctx, "GET", "/api/method/frappe.desk.query_report.run", mapToQueryParams(params), nil)
	if err != nil {
		return nil, err
	}
	if m, ok := payload["message"].(map[string]any); ok {
		return m, nil
	}
	return map[string]any{}, nil
}

// GetDocTypeViaLoad calls Frappe native frappe.desk.form.load.getdoctype (works for non-System-Manager users!).
func (c *Client) GetDocTypeViaLoad(ctx context.Context, doctype string) (map[string]any, error) {
	params := map[string]any{
		"doctype":     doctype,
		"with_parent": 1,
	}
	return c.RequestRawNoTriage(ctx, "GET", "/api/method/frappe.desk.form.load.getdoctype", mapToQueryParams(params), nil)
}

// GetDocTypeMetaV2 calls Frappe v2 /api/v2/doctype/{dt}/meta as secondary metadata path.
func (c *Client) GetDocTypeMetaV2(ctx context.Context, doctype string) (map[string]any, error) {
	return c.RequestRawNoTriage(ctx, "GET", "/api/v2/doctype/"+url.PathEscape(doctype)+"/meta", nil, nil)
}

// GetDocTypeResource calls legacy /api/resource/DocType/{dt} (System Manager fallback only).
func (c *Client) GetDocTypeResource(ctx context.Context, doctype string) (map[string]any, error) {
	payload, err := c.RequestRawNoTriage(ctx, "GET", requests.ResourcePath("DocType", doctype), nil, nil)
	if err != nil {
		return nil, err
	}
	if m, ok := payload["data"].(map[string]any); ok {
		return m, nil
	}
	return map[string]any{}, nil
}

// GetCustomFields fetches Custom Field records (legacy fallback when getdoctype is unavailable).
func (c *Client) GetCustomFields(ctx context.Context, doctype string) ([]map[string]any, error) {
	var all []map[string]any
	fields := []any{
		"fieldname", "label", "fieldtype", "options", "reqd", "read_only", "hidden",
		"in_list_view", "in_standard_filter", "default", "depends_on",
		"mandatory_depends_on", "precision", "length", "description", "permlevel", "idx",
	}
	for {
		page, err := c.ListDocs(ctx, ListOptions{
			DocType: "Custom Field",
			Fields:  fields,
			Filters: map[string]any{"dt": doctype},
			OrderBy: "idx asc",
			Limit:   500,
			Offset:  len(all),
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < 500 {
			return all, nil
		}
	}
}

// GetPropertySetters fetches Property Setter records (legacy fallback when getdoctype is unavailable).
func (c *Client) GetPropertySetters(ctx context.Context, doctype string) ([]map[string]any, error) {
	return c.ListDocs(ctx, ListOptions{
		DocType: "Property Setter",
		Fields:  []any{"field_name", "property", "value", "property_type"},
		Filters: map[string]any{"doc_type": doctype},
		Limit:   500,
		Offset:  0,
	})
}

// SearchLink calls frappe.desk.search.search_link (non-admin safe, respects user permissions).
func (c *Client) SearchLink(ctx context.Context, doctype, txt string, filters map[string]any, limit int) ([]map[string]any, error) {
	if limit < 1 {
		limit = 20
	}
	if limit > 500 {
		limit = 500
	}
	args := map[string]any{
		"doctype":     doctype,
		"txt":         txt,
		"page_length": limit,
	}
	if len(filters) > 0 {
		args["filters"] = filters
	}
	payload, err := c.RequestRawNoTriage(ctx, "POST", "/api/method/frappe.desk.search.search_link", nil, args)
	if err != nil {
		return nil, err
	}
	return toMapSlice(payload["message"]), nil
}

// GetErrorLogBaseline captures total Error Log count and latest record for zero-regression checks.
func (c *Client) GetErrorLogBaseline(ctx context.Context) map[string]any {
	total, err := c.GetCount(ctx, "Error Log", nil, "")
	if err != nil {
		return map[string]any{
			"accessible": false,
			"reason":     err.Error(),
		}
	}
	latestRows, err := c.ListDocs(ctx, ListOptions{
		DocType: "Error Log",
		Fields:  []any{"name", "creation", "method"},
		OrderBy: "creation desc",
		Limit:   1,
		Offset:  0,
	})
	var latest any
	if err == nil && len(latestRows) > 0 {
		latest = latestRows[0]
	}
	return map[string]any{
		"accessible":  true,
		"total_count": total,
		"latest":      latest,
	}
}

func mapToQueryParams(m map[string]any) *requests.QueryParams {
	if len(m) == 0 {
		return nil
	}
	qp := &requests.QueryParams{AsMap: m}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Deterministic ordering
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j-1] > keys[j]; j-- {
			keys[j-1], keys[j] = keys[j], keys[j-1]
		}
	}
	for _, k := range keys {
		qp.Pairs = append(qp.Pairs, requests.QueryPair{Key: k, Value: stringifyAny(m[k])})
	}
	return qp
}

func stringifyAny(v any) string {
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
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, err := requests.Canonical(x)
		if err != nil {
			return fmt.Sprintf("%v", x)
		}
		return string(b)
	}
}

func toMapSlice(v any) []map[string]any {
	items, ok := v.([]any)
	if !ok {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func toInt(v any) int {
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
