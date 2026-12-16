package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "erpnext-mcp: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return runServe(nil)
	}
	switch args[0] {
	case "serve":
		return runServe(args[1:])
	case "setup":
		return runSetup(args[1:])
	case "smoke":
		return runSmoke(args[1:])
	case "version", "--version", "-v":
		fmt.Printf("erpnext-mcp %s\n", config.Version)
		return nil
	case "help", "--help", "-h":
		printUsage()
		return nil
	default:
		if strings.HasPrefix(args[0], "-") {
			return runServe(args)
		}
		printUsage()
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `ERPNext-MCP %s — ERPNext/Frappe MCP server in Go

Usage:
  erpnext-mcp [flags]                    Start stdio MCP server (default)
  erpnext-mcp serve [flags]              Start MCP server (--transport stdio|http --listen 127.0.0.1:8080)
  erpnext-mcp setup [flags]              Interactive/flag wizard to create .env and print mcp.json snippet
  erpnext-mcp smoke [flags]              Strictly read-only live connectivity and Error Log +0 check
  erpnext-mcp version                    Print version
`, config.Version)
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	transport := fs.String("transport", "", "Transport mode: stdio or http (default from MCP_TRANSPORT or stdio)")
	listen := fs.String("listen", "", "HTTP listen address (default from MCP_HOST:MCP_PORT or 127.0.0.1:8080)")
	profile := fs.String("profile", "", "Tool profile: core or full (default from ERPNEXT_TOOL_PROFILE or core)")
	stateless := fs.Bool("stateless", false, "Use stateless Streamable HTTP mode")
	if err := fs.Parse(args); err != nil {
		return err
	}

	rt := mcpserver.NewRuntime(config.NewManager())
	defer rt.Close()

	// Resolve defaults from config if available (do not fail MCP startup if env is not yet configured).
	resolvedTransport := strings.ToLower(strings.TrimSpace(*transport))
	resolvedListen := strings.TrimSpace(*listen)
	resolvedProfile := strings.ToLower(strings.TrimSpace(*profile))

	if cfg, err := rt.Config.Current(); err == nil {
		if resolvedTransport == "" {
			resolvedTransport = cfg.Transport
		}
		if resolvedListen == "" {
			resolvedListen = net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
		}
		if resolvedProfile == "" {
			resolvedProfile = cfg.ToolProfile
		}
	} else {
		if resolvedTransport == "" {
			if v := strings.ToLower(strings.TrimSpace(os.Getenv("MCP_TRANSPORT"))); v != "" {
				resolvedTransport = v
			} else {
				resolvedTransport = "stdio"
			}
		}
		if resolvedListen == "" {
			host := strings.TrimSpace(os.Getenv("MCP_HOST"))
			if host == "" {
				host = "127.0.0.1"
			}
			port := strings.TrimSpace(os.Getenv("MCP_PORT"))
			if port == "" {
				port = "8080"
			}
			resolvedListen = net.JoinHostPort(host, port)
		}
		if resolvedProfile == "" {
			if v := strings.ToLower(strings.TrimSpace(os.Getenv("ERPNEXT_TOOL_PROFILE"))); v != "" {
				resolvedProfile = v
			} else {
				resolvedProfile = "core"
			}
		}
	}

	if resolvedProfile != "core" && resolvedProfile != "full" {
		return fmt.Errorf("invalid tool profile %q (expected 'core' or 'full')", resolvedProfile)
	}

	srv := mcpserver.NewServer(rt, resolvedProfile)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch resolvedTransport {
	case "stdio", "":
		return srv.Run(ctx, &mcp.StdioTransport{})

	case "http", "streamable-http":
		warnIfNonLoopback(resolvedListen)
		handler := mcpserver.NewStreamableHTTPHandler(srv, &mcp.StreamableHTTPOptions{
			Stateless: *stateless,
		})
		mux := http.NewServeMux()
		mux.Handle("/mcp", handler)
		mux.Handle("/", handler)

		httpSrv := &http.Server{
			Addr:              resolvedListen,
			Handler:           mux,
			ReadHeaderTimeout: 15 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = httpSrv.Shutdown(shutCtx)
		}()
		fmt.Fprintf(os.Stderr, "erpnext-mcp %s listening on http://%s/mcp (profile=%s)\n", config.Version, resolvedListen, resolvedProfile)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil

	default:
		return fmt.Errorf("unsupported transport %q (expected 'stdio' or 'http')", resolvedTransport)
	}
}

func warnIfNonLoopback(addr string) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "127.0.0.1" || h == "localhost" || h == "::1" {
		return
	}
	fmt.Fprintf(os.Stderr,
		"WARNING: Listening on non-loopback address %q. ERPNext-MCP HTTP transport relies on hosting-layer TLS/auth or per-request Authorization pass-through; never expose unauthenticated on untrusted networks.\n",
		addr,
	)
}
