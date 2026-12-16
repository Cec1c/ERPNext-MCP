package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func baseEnv(extra map[string]string) map[string]string {
	m := map[string]string{
		"ERPNEXT_URL":        "https://erpnext.example",
		"ERPNEXT_API_KEY":    "key123",
		"ERPNEXT_API_SECRET": "secret456",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestParseDotEnvSemantics(t *testing.T) {
	raw := "\xEF\xBB\xBF# comment\r\n" +
		"export ERPNEXT_URL=https://site.example # inline comment\r\n" +
		"ERPNEXT_API_KEY='single#literal'\r\n" +
		"ERPNEXT_API_SECRET=\"double\\nquoted\"\r\n" +
		"EMPTY=\r\n"
	got := ParseDotEnv([]byte(raw))
	if got["ERPNEXT_URL"] != "https://site.example" {
		t.Fatalf("unexpected url: %q", got["ERPNEXT_URL"])
	}
	if got["ERPNEXT_API_KEY"] != "single#literal" {
		t.Fatalf("unexpected key: %q", got["ERPNEXT_API_KEY"])
	}
	if got["ERPNEXT_API_SECRET"] != "double\nquoted" {
		t.Fatalf("unexpected secret: %q", got["ERPNEXT_API_SECRET"])
	}
	if got["EMPTY"] != "" {
		t.Fatalf("expected empty value, got %q", got["EMPTY"])
	}
}

func TestSafeModeTiersAndDefaults(t *testing.T) {
	s, err := LoadFromMap(baseEnv(map[string]string{
		"ERPNEXT_ALLOWLIST_FILE":   "missing.toml",
		"ERPNEXT_ALLOWED_DOCTYPES": "Item",
	}), "", 0)
	if err != nil {
		t.Fatalf("LoadFromMap failed: %v", err)
	}
	if s.SafeMode != 0 {
		t.Fatalf("expected default safe_mode=0, got %d", s.SafeMode)
	}
	if s.ToolProfile != "core" {
		t.Fatalf("expected default tool_profile=core, got %q", s.ToolProfile)
	}
	if s.InlineResultBytes != 32768 {
		t.Fatalf("expected default inline_result_bytes=32768, got %d", s.InlineResultBytes)
	}
	if s.ArtifactTTL != 24*time.Hour {
		t.Fatalf("expected default artifact ttl=24h, got %v", s.ArtifactTTL)
	}
	if len(s.IgnoredLegacyKeys) != 2 {
		t.Fatalf("expected 2 ignored legacy keys, got %v", s.IgnoredLegacyKeys)
	}
	if strings.Contains(s.String(), "secret456") {
		t.Fatalf("String() leaked secret: %s", s.String())
	}

	for _, valid := range []string{"0", "1", "2"} {
		if _, err := LoadFromMap(baseEnv(map[string]string{"safe_mode": valid}), "", 0); err != nil {
			t.Fatalf("safe_mode=%s should be valid: %v", valid, err)
		}
	}
	for _, bad := range []string{"true", "false", "3", "-1"} {
		if _, err := LoadFromMap(baseEnv(map[string]string{"safe_mode": bad}), "", 0); err == nil {
			t.Fatalf("safe_mode=%s should fail", bad)
		}
	}
	if _, err := LoadFromMap(baseEnv(map[string]string{"ERPNEXT_MAX_CONNECTIONS": "0.5"}), "", 0); err == nil {
		t.Fatal("non-integer ERPNEXT_MAX_CONNECTIONS should fail")
	}
}

func TestMissingExplicitEnvFileRefusesFallback(t *testing.T) {
	t.Setenv("ERPNEXT_ENV_FILE", filepath.Join(t.TempDir(), "does-not-exist.env"))
	_, err := LoadFromEnv()
	if err == nil || !strings.Contains(err.Error(), "refusing fallback") {
		t.Fatalf("expected refusing fallback error, got %v", err)
	}
}

func TestEnvFilePrecedenceAndHotReload(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env.test")
	content1 := "ERPNEXT_URL=https://a.example\nERPNEXT_API_KEY=k1\nERPNEXT_API_SECRET=s1\nsafe_mode=1\nERPNEXT_ENV_LABEL=test\n"
	if err := os.WriteFile(envPath, []byte(content1), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ERPNEXT_ENV_FILE", envPath)
	t.Setenv("safe_mode", "0") // stale process env must be overridden by env file

	mgr := NewManager()
	s1, err := mgr.Current()
	if err != nil {
		t.Fatalf("Current() failed: %v", err)
	}
	if s1.SafeMode != 1 || s1.ERPNextURL != "https://a.example" || s1.EnvLabel != "test" {
		t.Fatalf("unexpected initial settings: %+v", s1)
	}

	// Update env file and advance mtime to trigger hot reload.
	content2 := "ERPNEXT_URL=https://b.example\nERPNEXT_ACCESS_TOKEN=oauth-tok\nsafe_mode=2\nERPNEXT_TOOL_PROFILE=full\n"
	if err := os.WriteFile(envPath, []byte(content2), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(envPath, future, future)

	s2, err := mgr.Current()
	if err != nil {
		t.Fatalf("hot reload failed: %v", err)
	}
	if s2.SafeMode != 2 || s2.ERPNextURL != "https://b.example" || s2.ToolProfile != "full" {
		t.Fatalf("expected hot-reloaded settings, got %+v", s2)
	}
	if s2.Identity() == s1.Identity() {
		t.Fatal("expected Identity() to change on credential/target change")
	}
	if s2.AuthHeader() != "Bearer oauth-tok" {
		t.Fatalf("expected bearer auth header, got %q", s2.AuthHeader())
	}
}

func TestValidateLocalPathAndInvalidURLs(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	s, err := LoadFromMap(baseEnv(map[string]string{
		"ERPNEXT_ALLOWED_LOCAL_ROOTS": root,
	}), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	inFile := filepath.Join(root, "script.py")
	if err := os.WriteFile(inFile, []byte("print(1)"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ValidateLocalPath(inFile, true); err != nil || got == "" {
		t.Fatalf("expected valid path inside root, got err=%v", err)
	}
	if _, err := s.ValidateLocalPath(filepath.Join(outside, "escape.py"), false); err == nil {
		t.Fatal("expected error for path outside allowed roots")
	}
	if _, err := s.ValidateLocalPath(filepath.Join(root, "..", "escape.py"), false); err == nil {
		t.Fatal("expected error for path traversal")
	}

	for _, badURL := range []string{"ftp://host", "https://user:pass@host", "https://host?a=1", "https://host#frag"} {
		if _, err := LoadFromMap(baseEnv(map[string]string{"ERPNEXT_URL": badURL}), "", 0); err == nil {
			t.Fatalf("expected URL %q to fail validation", badURL)
		}
	}
}

func TestWithRequestAuthIsolatesIdentity(t *testing.T) {
	s, err := LoadFromMap(baseEnv(nil), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	d := s.WithRequestAuth("Bearer caller-token", "site2.example")
	if d.Identity() == s.Identity() {
		t.Fatal("expected derived identity to differ")
	}
	if d.AuthHeader() != "Bearer caller-token" || d.Site != "site2.example" {
		t.Fatalf("unexpected derived settings: %s", d.String())
	}
}
