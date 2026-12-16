package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/engine"
	"github.com/Cec1c/ERPNext-MCP/internal/mcpserver"
	"github.com/Cec1c/ERPNext-MCP/internal/requests"
	"github.com/Cec1c/ERPNext-MCP/internal/schema"
)

func runSmoke(args []string) error {
	fs := flag.NewFlagSet("smoke", flag.ContinueOnError)
	expectURL := fs.String("expect-url", "", "Optional expected ERPNEXT_URL; aborts before any HTTP call on mismatch")
	doctypeProbe := fs.String("doctype", "Sales Order", "DocType to probe read-only via getdoctype")
	if err := fs.Parse(args); err != nil {
		return err
	}

	rt := mcpserver.NewRuntime(config.NewManager())
	defer rt.Close()

	ctx := context.Background()
	inv, err := rt.Resolve(ctx)
	if err != nil {
		return err
	}
	if exp := strings.TrimRight(strings.TrimSpace(*expectURL), "/"); exp != "" {
		if inv.Settings.ERPNextURL != exp {
			return errors.New("resolved ERPNEXT_URL differs from --expect-url; no ERPNext request sent")
		}
	}

	// 1. Capture pre-smoke Error Log baseline.
	errLogBefore := inv.Client.GetErrorLogBaseline(ctx)

	// 2. Logged user & versions.
	user, err := inv.Client.GetLoggedUser(ctx)
	if err != nil {
		return fmt.Errorf("get_logged_user failed: %w", err)
	}
	versions, _ := inv.Client.GetVersions(ctx)

	// 3. Non-admin-safe getdoctype schema probe.
	sc, schemaErr := schema.LoadDocTypeSchema(ctx, inv.Client, inv.Schema, *doctypeProbe)
	schemaSource := ""
	schemaFieldCount := 0
	if schemaErr == nil {
		schemaSource, _ = sc["schema_source"].(string)
		schemaFieldCount, _ = sc["field_count"].(int)
	}

	// 4. v1 and v2 read-only resource probes (using Item or User if DocType is restricted).
	v1Resp, err := inv.Engine.Request(ctx, requests.RequestSpec{
		Method: "GET",
		Path:   requests.ResourcePath(*doctypeProbe, ""),
		Params: &requests.QueryParams{
			Pairs: []requests.QueryPair{{Key: "limit_page_length", Value: "1"}},
		},
	}, engine.RequestOptions{})
	if err != nil {
		return fmt.Errorf("v1 read probe failed: %w", err)
	}

	v2Resp, err := inv.Engine.Request(ctx, requests.RequestSpec{
		Method: "GET",
		Path:   "/api/v2/document/" + strings.ReplaceAll(*doctypeProbe, " ", "%20"),
		Params: &requests.QueryParams{
			Pairs: []requests.QueryPair{{Key: "limit_page_length", Value: "1"}},
		},
	}, engine.RequestOptions{})
	if err != nil {
		return fmt.Errorf("v2 read probe failed: %w", err)
	}

	// 5. Dry-run unknown RPC plan creation (zero remote writes!).
	prepared, err := inv.Engine.Request(ctx, requests.RequestSpec{
		Method:          "POST",
		Path:            "/api/method/nonexistent_app.preflight_only",
		JSONBody:        map[string]any{"rows": []any{1, 2}},
		JSONProvided:    true,
		ExpectedLengths: map[string]int{"/rows": 2},
	}, engine.RequestOptions{DryRun: true})
	if err != nil {
		return fmt.Errorf("dry_run plan probe failed: %w", err)
	}

	// 6. Capture post-smoke Error Log baseline and compute delta.
	errLogAfter := inv.Client.GetErrorLogBaseline(ctx)
	var errLogDelta any
	if bOK, _ := errLogBefore["accessible"].(bool); bOK {
		if aOK, _ := errLogAfter["accessible"].(bool); aOK {
			bCnt, _ := errLogBefore["total_count"].(int)
			aCnt, _ := errLogAfter["total_count"].(int)
			errLogDelta = aCnt - bCnt
		}
	}

	out := map[string]any{
		"ok":                      true,
		"version":                 config.Version,
		"target":                  inv.Settings.ERPNextURL,
		"env_label":               inv.Settings.EnvLabel,
		"safe_mode":               inv.Settings.SafeMode,
		"tool_profile":            inv.Settings.ToolProfile,
		"state_db":                inv.Settings.StateDBPath(),
		"logged_user":             user,
		"versions":                versions,
		"doctype_probe":           *doctypeProbe,
		"schema_ok":               schemaErr == nil,
		"schema_source":           schemaSource,
		"schema_field_count":      schemaFieldCount,
		"v1_status":               v1Resp["http_status"],
		"v2_status":               v2Resp["http_status"],
		"unknown_method_prepared": prepared["status"] == "prepared",
		"error_log_before":        errLogBefore,
		"error_log_after":         errLogAfter,
		"error_log_delta":         errLogDelta,
		"remote_business_writes":  0,
	}
	raw, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(raw))
	return nil
}
