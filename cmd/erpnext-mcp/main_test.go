package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCLIVersionAndNonInteractiveSetup(t *testing.T) {
	if err := run([]string{"version"}); err != nil {
		t.Fatalf("version subcommand failed: %v", err)
	}

	dir := t.TempDir()
	envOut := filepath.Join(dir, ".env.generated")
	err := run([]string{
		"setup",
		"--non-interactive",
		"--url", "https://erp.example.com",
		"--api-key", "k1",
		"--api-secret", "s1",
		"--env-label", "test",
		"--safe-mode", "1",
		"--profile", "core",
		"--env-file", envOut,
	})
	if err != nil {
		t.Fatalf("setup --non-interactive failed: %v", err)
	}
	raw, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	txt := string(raw)
	if !strings.Contains(txt, "ERPNEXT_URL=https://erp.example.com") ||
		!strings.Contains(txt, "safe_mode=1") ||
		!strings.Contains(txt, "ERPNEXT_ENV_LABEL=test") {
		t.Fatalf("unexpected generated .env contents:\n%s", txt)
	}

	t.Setenv("ERPNEXT_ENV_FILE", envOut)
	s, err := config.LoadFromEnv()
	if err != nil {
		t.Fatalf("generated .env failed LoadFromEnv: %v", err)
	}
	if s.SafeMode != 1 || s.EnvLabel != "test" || s.ToolProfile != "core" {
		t.Fatalf("unexpected loaded settings from setup: %+v", s)
	}
}

func TestStdioSubprocessE2E(t *testing.T) {
	// Build a temporary binary in t.TempDir() and drive it over real MCP StdioTransport.
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/method/frappe.auth.get_logged_user":
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "stdio.user@example.com"})
		case "/api/method/frappe.utils.change_log.get_versions":
			_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"frappe": map[string]any{"version": "16.32.0"}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
		}
	}))
	defer mockSrv.Close()

	dir := t.TempDir()
	binName := "erpnext-mcp-test"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(dir, binName)
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build test binary failed: %v\n%s", err, string(out))
	}

	envPath := filepath.Join(dir, ".env.stdio")
	envContent := "ERPNEXT_URL=" + mockSrv.URL + "\n" +
		"ERPNEXT_API_KEY=k\nERPNEXT_API_SECRET=s\n" +
		"ERPNEXT_ENV_LABEL=stdio-e2e\nsafe_mode=0\n" +
		"ERPNEXT_STATE_DIR=" + filepath.Join(dir, "state") + "\n"
	if err := os.WriteFile(envPath, []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath)
	cmd.Env = append(os.Environ(), "ERPNEXT_ENV_FILE="+envPath)

	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-e2e-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("Stdio CommandTransport connect failed: %v", err)
	}
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 18 {
		t.Fatalf("expected 18 tools over stdio, got %d err=%v", len(tools.Tools), err)
	}

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "erpnext_health_check",
		Arguments: map[string]any{},
	})
	if err != nil || res.IsError {
		t.Fatalf("stdio erpnext_health_check failed: err=%v res=%+v", err, res)
	}
	tc := res.Content[0].(*mcp.TextContent)
	if !strings.Contains(tc.Text, "stdio.user@example.com") || !strings.Contains(tc.Text, `"env_label":"stdio-e2e"`) {
		t.Fatalf("unexpected stdio health_check payload: %s", tc.Text)
	}
}
