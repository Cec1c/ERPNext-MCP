package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const Version = "1.0.0"

// Settings holds immutable, validated runtime configuration for one ERPNext target.
type Settings struct {
	ERPNextURL              string
	Site                    string
	APIKey                  string
	APISecret               string
	AccessToken             string
	SafeMode                int    // 0: direct, 1: confirm sensitive, 2: confirm all writes
	ToolProfile             string // "core" (default) | "full"
	EnvLabel                string // optional human watermark e.g. "prod", "test"
	EnvFile                 string
	EnvFileMtimeNs          int64
	StateDir                string
	AllowedLocalRoots       []string
	Timeout                 time.Duration
	Transport               string
	Host                    string
	Port                    int
	MaxConnections          int
	MaxKeepaliveConnections int
	KeepaliveExpiry         time.Duration
	MetadataCacheTTL        time.Duration
	MetadataCacheMaxEntries int
	PlanTTL                 time.Duration
	ArtifactTTL             time.Duration
	InlineResultBytes       int
	MaxArtifactBytes        int
	MaxStateBytes           int64
	IgnoredLegacyKeys       []string
}

// String redacts all credentials so Settings can never leak secrets in logs.
func (s Settings) String() string {
	return fmt.Sprintf(
		"Settings{url=%q, site=%q, env_label=%q, safe_mode=%d, tool_profile=%q, identity=%s}",
		s.ERPNextURL, s.Site, s.EnvLabel, s.SafeMode, s.ToolProfile, s.IdentityShort(),
	)
}

// Identity returns a credential-scoped SHA-256 hex fingerprint for this target.
func (s Settings) Identity() string {
	var siteVal any
	if s.Site != "" {
		siteVal = s.Site
	}
	payload := []any{s.ERPNextURL, siteVal, s.APIKey, s.APISecret, s.AccessToken}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// IdentityShort returns the first 8 hex characters of Identity for isolated DB filenames.
func (s Settings) IdentityShort() string {
	id := s.Identity()
	if len(id) >= 8 {
		return id[:8]
	}
	return id
}

// StateDBPath returns the target/identity-isolated SQLite database file path.
func (s Settings) StateDBPath() string {
	return filepath.Join(s.StateDir, "state-"+s.IdentityShort()+".sqlite3")
}

// AuthHeader returns the formatted Frappe Authorization header value.
func (s Settings) AuthHeader() string {
	if s.AccessToken != "" {
		return "Bearer " + s.AccessToken
	}
	return "token " + s.APIKey + ":" + s.APISecret
}

// WithRequestAuth derives a per-request Settings for Streamable HTTP credential pass-through.
// When authHeader is empty, the configured env credentials are preserved.
func (s Settings) WithRequestAuth(authHeader, siteHeader string) Settings {
	derived := s
	if trimmed := strings.TrimSpace(siteHeader); trimmed != "" {
		derived.Site = trimmed
	}
	auth := strings.TrimSpace(authHeader)
	if auth == "" {
		return derived
	}
	lower := strings.ToLower(auth)
	switch {
	case strings.HasPrefix(lower, "bearer "):
		derived.AccessToken = strings.TrimSpace(auth[len("bearer "):])
		derived.APIKey = ""
		derived.APISecret = ""
	case strings.HasPrefix(lower, "token "):
		rest := strings.TrimSpace(auth[len("token "):])
		if k, sec, ok := strings.Cut(rest, ":"); ok && k != "" && sec != "" {
			derived.APIKey = k
			derived.APISecret = sec
			derived.AccessToken = ""
		}
	}
	return derived
}

// Watermark returns the target/site/env_label identification block attached to receipts.
func (s Settings) Watermark() map[string]any {
	wm := map[string]any{
		"target": s.ERPNextURL,
	}
	if s.Site != "" {
		wm["site"] = s.Site
	}
	if s.EnvLabel != "" {
		wm["env_label"] = s.EnvLabel
	}
	return wm
}

// PublicStatus returns non-secret configuration telemetry for erpnext_config_status.
func (s Settings) PublicStatus() map[string]any {
	var siteVal any
	if s.Site != "" {
		siteVal = s.Site
	}
	var envFileVal any
	var envMtimeVal any
	if s.EnvFile != "" {
		envFileVal = s.EnvFile
		envMtimeVal = s.EnvFileMtimeNs
	}
	var envLabelVal any
	if s.EnvLabel != "" {
		envLabelVal = s.EnvLabel
	}
	ignored := s.IgnoredLegacyKeys
	if ignored == nil {
		ignored = []string{}
	}
	roots := s.AllowedLocalRoots
	if roots == nil {
		roots = []string{}
	}
	return map[string]any{
		"target":                s.ERPNextURL,
		"url":                   s.ERPNextURL,
		"erpnext_url":           s.ERPNextURL,
		"site":                  siteVal,
		"env_label":             envLabelVal,
		"env_file":              envFileVal,
		"env_file_mtime_ns":     envMtimeVal,
		"safe_mode":             s.SafeMode,
		"tool_profile":          s.ToolProfile,
		"state_dir":             s.StateDir,
		"state_db":              s.StateDBPath(),
		"identity_prefix":       s.IdentityShort(),
		"authorization":         "erpnext_permissions",
		"mcp_allowlist_enabled": false,
		"ignored_legacy_keys":   ignored,
		"confirmation_source":   "agent_attestation",
		"plan_ttl_seconds":      int(s.PlanTTL.Seconds()),
		"artifact_ttl_hours":    s.ArtifactTTL.Hours(),
		"inline_result_bytes":   s.InlineResultBytes,
		"max_artifact_bytes":    s.MaxArtifactBytes,
		"max_state_bytes":       s.MaxStateBytes,
		"allowed_local_roots":   roots,
		"transport":             s.Transport,
	}
}

// ValidateLocalPath resolves path and confirms it sits strictly inside AllowedLocalRoots.
// When mustExist is false, the nearest existing ancestor is symlink-resolved to prevent escapes.
func (s Settings) ValidateLocalPath(rawPath string, mustExist bool) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", errors.New("path must not be empty")
	}
	if len(s.AllowedLocalRoots) == 0 {
		return "", errors.New("no allowed local roots configured")
	}
	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(s.AllowedLocalRoots[0], candidate)
	}
	absPath, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("invalid path: %w", err)
	}

	resolved, err := resolvePathSafely(absPath, mustExist)
	if err != nil {
		return "", err
	}

	for _, root := range s.AllowedLocalRoots {
		resolvedRoot, err := resolvePathSafely(root, false)
		if err != nil {
			continue
		}
		if pathWithinRoot(resolved, resolvedRoot) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("path %q is outside configured ERPNEXT_ALLOWED_LOCAL_ROOTS", rawPath)
}

func resolvePathSafely(absPath string, mustExist bool) (string, error) {
	cleaned := filepath.Clean(absPath)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved), nil
	} else if mustExist {
		return "", fmt.Errorf("path does not exist or cannot be resolved: %w", err)
	}
	// Walk up until an existing parent is found, then re-append the suffix.
	var tail []string
	cur := cleaned
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}

func pathWithinRoot(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

// LoadFromEnv resolves configuration from ERPNEXT_ENV_FILE (explicit, no fallback) or cwd .env + process env.
func LoadFromEnv() (Settings, error) {
	values, envFile, mtimeNs, err := loadEnvValues()
	if err != nil {
		return Settings{}, err
	}
	return LoadFromMap(values, envFile, mtimeNs)
}

// LoadFromMap parses and validates Settings from a flat key/value map.
func LoadFromMap(values map[string]string, envFile string, mtimeNs int64) (Settings, error) {
	rawURL := strings.TrimRight(strings.TrimSpace(values["ERPNEXT_URL"]), "/")
	if err := validateBaseURL(rawURL); err != nil {
		return Settings{}, err
	}

	token := strings.TrimSpace(values["ERPNEXT_ACCESS_TOKEN"])
	apiKey := strings.TrimSpace(values["ERPNEXT_API_KEY"])
	apiSecret := strings.TrimSpace(values["ERPNEXT_API_SECRET"])
	if token == "" && (apiKey == "" || apiSecret == "") {
		return Settings{}, errors.New("configure ERPNEXT_API_KEY/ERPNEXT_API_SECRET or ERPNEXT_ACCESS_TOKEN")
	}

	safeRaw := strings.TrimSpace(firstPresent(values, "safe_mode", "SAFE_MODE"))
	if safeRaw == "" {
		safeRaw = "0"
	}
	var safeMode int
	switch safeRaw {
	case "0":
		safeMode = 0
	case "1":
		safeMode = 1
	case "2":
		safeMode = 2
	default:
		return Settings{}, errors.New("safe_mode must be 0, 1, or 2")
	}

	profile := strings.ToLower(strings.TrimSpace(values["ERPNEXT_TOOL_PROFILE"]))
	if profile == "" {
		profile = "core"
	}
	if profile != "core" && profile != "full" {
		return Settings{}, errors.New("ERPNEXT_TOOL_PROFILE must be 'core' or 'full'")
	}

	baseDir, err := os.Getwd()
	if err != nil {
		baseDir = "."
	}
	if envFile != "" {
		baseDir = filepath.Dir(envFile)
	}

	stateDirRaw := strings.TrimSpace(values["ERPNEXT_STATE_DIR"])
	if stateDirRaw == "" {
		stateDirRaw = ".mcp-state"
	}
	stateDir := stateDirRaw
	if !filepath.IsAbs(stateDir) {
		stateDir = filepath.Join(baseDir, stateDir)
	}
	if absState, err := filepath.Abs(stateDir); err == nil {
		stateDir = absState
	}

	roots, err := parseAllowedLocalRoots(values["ERPNEXT_ALLOWED_LOCAL_ROOTS"], baseDir)
	if err != nil {
		return Settings{}, err
	}

	timeoutSec, err := parseFloat(values, "ERPNEXT_TIMEOUT", 30, false)
	if err != nil {
		return Settings{}, err
	}
	maxConns, err := parseInt(values, "ERPNEXT_MAX_CONNECTIONS", 8, false)
	if err != nil {
		return Settings{}, err
	}
	maxKeepalive, err := parseInt(values, "ERPNEXT_MAX_KEEPALIVE_CONNECTIONS", 4, true)
	if err != nil {
		return Settings{}, err
	}
	if maxKeepalive > maxConns {
		return Settings{}, errors.New("ERPNEXT_MAX_KEEPALIVE_CONNECTIONS must not exceed ERPNEXT_MAX_CONNECTIONS")
	}
	keepaliveSec, err := parseFloat(values, "ERPNEXT_KEEPALIVE_EXPIRY", 30, true)
	if err != nil {
		return Settings{}, err
	}
	metaTTLSec, err := parseFloat(values, "ERPNEXT_METADATA_CACHE_TTL", 60, true)
	if err != nil {
		return Settings{}, err
	}
	metaMaxEntries, err := parseInt(values, "ERPNEXT_METADATA_CACHE_MAX_ENTRIES", 256, false)
	if err != nil {
		return Settings{}, err
	}
	planTTLSec, err := parseInt(values, "ERPNEXT_PLAN_TTL", 3600, false)
	if err != nil {
		return Settings{}, err
	}
	artifactTTLHours, err := parseFloat(values, "ERPNEXT_ARTIFACT_TTL_HOURS", 24, true)
	if err != nil {
		return Settings{}, err
	}
	inlineBytes, err := parseInt(values, "ERPNEXT_INLINE_RESULT_BYTES", 32768, false)
	if err != nil {
		return Settings{}, err
	}
	if inlineBytes < 1024 {
		return Settings{}, errors.New("ERPNEXT_INLINE_RESULT_BYTES must be at least 1024")
	}
	maxArtifactBytes, err := parseInt(values, "ERPNEXT_MAX_ARTIFACT_BYTES", 67108864, false)
	if err != nil {
		return Settings{}, err
	}
	maxStateBytes, err := parseInt64(values, "ERPNEXT_MAX_STATE_BYTES", 536870912, false)
	if err != nil {
		return Settings{}, err
	}
	port, err := parseInt(values, "MCP_PORT", 8080, false)
	if err != nil {
		return Settings{}, err
	}
	transport := strings.ToLower(strings.TrimSpace(values["MCP_TRANSPORT"]))
	if transport == "" {
		transport = "stdio"
	}
	host := strings.TrimSpace(values["MCP_HOST"])
	if host == "" {
		host = "127.0.0.1"
	}

	var ignored []string
	for k := range values {
		if k == "ERPNEXT_ALLOWED_LOCAL_ROOTS" {
			continue
		}
		if strings.HasPrefix(k, "ERPNEXT_ALLOWED_") ||
			strings.HasPrefix(k, "ERPNEXT_READ_ALLOWED_") ||
			strings.HasPrefix(k, "ERPNEXT_DELETE_ALLOWED_") ||
			k == "ERPNEXT_ALLOWLIST_FILE" ||
			k == "ERPNEXT_CLIENT_CACHE_MAX_TARGETS" {
			ignored = append(ignored, k)
		}
	}
	sort.Strings(ignored)

	return Settings{
		ERPNextURL:              rawURL,
		Site:                    strings.TrimSpace(values["ERPNEXT_SITE"]),
		APIKey:                  apiKey,
		APISecret:               apiSecret,
		AccessToken:             token,
		SafeMode:                safeMode,
		ToolProfile:             profile,
		EnvLabel:                strings.TrimSpace(values["ERPNEXT_ENV_LABEL"]),
		EnvFile:                 envFile,
		EnvFileMtimeNs:          mtimeNs,
		StateDir:                stateDir,
		AllowedLocalRoots:       roots,
		Timeout:                 time.Duration(timeoutSec * float64(time.Second)),
		Transport:               transport,
		Host:                    host,
		Port:                    port,
		MaxConnections:          maxConns,
		MaxKeepaliveConnections: maxKeepalive,
		KeepaliveExpiry:         time.Duration(keepaliveSec * float64(time.Second)),
		MetadataCacheTTL:        time.Duration(metaTTLSec * float64(time.Second)),
		MetadataCacheMaxEntries: metaMaxEntries,
		PlanTTL:                 time.Duration(planTTLSec) * time.Second,
		ArtifactTTL:             time.Duration(artifactTTLHours * float64(time.Hour)),
		InlineResultBytes:       inlineBytes,
		MaxArtifactBytes:        maxArtifactBytes,
		MaxStateBytes:           maxStateBytes,
		IgnoredLegacyKeys:       ignored,
	}, nil
}

func validateBaseURL(raw string) error {
	if raw == "" {
		return errors.New("ERPNEXT_URL must be an HTTP(S) base URL without credentials/query")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return errors.New("ERPNEXT_URL must be an HTTP(S) base URL without credentials/query")
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Hostname() == "" ||
		parsed.User != nil ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return errors.New("ERPNEXT_URL must be an HTTP(S) base URL without credentials/query")
	}
	return nil
}

func parseAllowedLocalRoots(raw, baseDir string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		abs, err := filepath.Abs(baseDir)
		if err != nil {
			return nil, err
		}
		return []string{filepath.Clean(abs)}, nil
	}
	var parts []string
	if strings.ContainsRune(trimmed, filepath.ListSeparator) {
		parts = filepath.SplitList(trimmed)
	} else if strings.Contains(trimmed, ",") {
		parts = strings.Split(trimmed, ",")
	} else {
		parts = []string{trimmed}
	}
	var roots []string
	seen := make(map[string]struct{})
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(baseDir, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("invalid ERPNEXT_ALLOWED_LOCAL_ROOTS entry %q: %w", p, err)
		}
		cleaned := filepath.Clean(abs)
		if _, ok := seen[cleaned]; !ok {
			seen[cleaned] = struct{}{}
			roots = append(roots, cleaned)
		}
	}
	if len(roots) == 0 {
		return nil, errors.New("ERPNEXT_ALLOWED_LOCAL_ROOTS must contain at least one directory")
	}
	return roots, nil
}

func loadEnvValues() (map[string]string, string, int64, error) {
	explicit := strings.TrimSpace(os.Getenv("ERPNEXT_ENV_FILE"))
	var candidate string
	var mtimeNs int64

	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return nil, "", 0, fmt.Errorf("invalid ERPNEXT_ENV_FILE: %w", err)
		}
		info, err := os.Stat(abs)
		if err != nil || info.IsDir() {
			return nil, "", 0, errors.New("ERPNEXT_ENV_FILE does not exist; refusing fallback to another target")
		}
		candidate = abs
		mtimeNs = info.ModTime().UnixNano()
	} else {
		if cwd, err := os.Getwd(); err == nil {
			p := filepath.Join(cwd, ".env")
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				candidate = p
				mtimeNs = info.ModTime().UnixNano()
			}
		}
	}

	values := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			values[k] = v
		}
	}
	// Env-file values take precedence over stale process environment variables.
	if candidate != "" {
		fileVals, err := ParseDotEnvFile(candidate)
		if err != nil {
			return nil, "", 0, fmt.Errorf("failed reading env file %q: %w", candidate, err)
		}
		for k, v := range fileVals {
			values[k] = v
		}
	}
	return values, candidate, mtimeNs, nil
}

func firstPresent(values map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := values[k]; ok {
			return v
		}
	}
	return ""
}

func parseFloat(values map[string]string, key string, def float64, allowZero bool) (float64, error) {
	raw, ok := values[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || (allowZero && n < 0) || (!allowZero && n <= 0) {
		kind := "positive"
		if allowZero {
			kind = "non-negative"
		}
		return 0, fmt.Errorf("%s must be %s", key, kind)
	}
	return n, nil
}

func parseInt(values map[string]string, key string, def int, allowZero bool) (int, error) {
	f, err := parseFloat(values, key, float64(def), allowZero)
	if err != nil {
		return 0, err
	}
	if math.Trunc(f) != f {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	return int(f), nil
}

func parseInt64(values map[string]string, key string, def int64, allowZero bool) (int64, error) {
	raw, ok := values[key]
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || (allowZero && n < 0) || (!allowZero && n <= 0) {
		kind := "positive"
		if allowZero {
			kind = "non-negative"
		}
		return 0, fmt.Errorf("%s must be a %s integer", key, kind)
	}
	return n, nil
}

// Manager caches loaded Settings and automatically hot-reloads when env_file mtime changes.
type Manager struct {
	mu      sync.RWMutex
	static  bool
	loaded  bool
	current Settings
}

// NewManager creates a hot-reloading environment-backed Settings manager.
func NewManager() *Manager {
	return &Manager{}
}

// NewStaticManager creates a fixed Settings manager (useful for tests or CLI overrides).
func NewStaticManager(s Settings) *Manager {
	return &Manager{static: true, loaded: true, current: s}
}

// Current returns up-to-date Settings, hot-reloading if env_file mtime changed.
func (m *Manager) Current() (Settings, error) {
	m.mu.RLock()
	if m.static {
		s := m.current
		m.mu.RUnlock()
		return s, nil
	}
	if m.loaded {
		cached := m.current
		if !needsReload(cached) {
			m.mu.RUnlock()
			return cached, nil
		}
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.static {
		return m.current, nil
	}
	if m.loaded && !needsReload(m.current) {
		return m.current, nil
	}
	fresh, err := LoadFromEnv()
	if err != nil {
		return Settings{}, err
	}
	m.current = fresh
	m.loaded = true
	return fresh, nil
}

func needsReload(cached Settings) bool {
	explicit := strings.TrimSpace(os.Getenv("ERPNEXT_ENV_FILE"))
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil || abs != cached.EnvFile {
			return true
		}
		info, err := os.Stat(abs)
		if err != nil {
			return true
		}
		return info.ModTime().UnixNano() != cached.EnvFileMtimeNs
	}
	if cached.EnvFile != "" {
		info, err := os.Stat(cached.EnvFile)
		if err != nil {
			return true
		}
		return info.ModTime().UnixNano() != cached.EnvFileMtimeNs
	}
	return true
}
