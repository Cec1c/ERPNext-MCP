package mcpserver

import (
	"context"
	"net/http"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/engine"
	"github.com/Cec1c/ERPNext-MCP/internal/frappe"
	"github.com/Cec1c/ERPNext-MCP/internal/schema"
	"github.com/Cec1c/ERPNext-MCP/internal/state"
)

type requestAuthContextKey struct{}

type requestAuth struct {
	authorization string
	site          string
}

// WithHTTPRequestAuth stores optional HTTP Authorization and X-Frappe-Site-Name headers in ctx.
func WithHTTPRequestAuth(ctx context.Context, r *http.Request) context.Context {
	auth := r.Header.Get("Authorization")
	site := r.Header.Get("X-Frappe-Site-Name")
	if auth == "" && site == "" {
		return ctx
	}
	return context.WithValue(ctx, requestAuthContextKey{}, requestAuth{
		authorization: auth,
		site:          site,
	})
}

// Runtime holds process-level shared pools (persistent HTTP keep-alive clients, SQLite WAL stores,
// DocType metadata cache, and hot-reloading config manager).
type Runtime struct {
	Config  *config.Manager
	Clients *frappe.ClientPool
	Stores  *state.Pool
	Schema  *schema.Cache
}

// NewRuntime creates a Runtime with persistent HTTP connection pooling, WAL state pooling,
// and non-admin 403 triage enrichment wired together.
func NewRuntime(cfgMgr *config.Manager) *Runtime {
	if cfgMgr == nil {
		cfgMgr = config.NewManager()
	}
	cache := schema.NewCache()
	clients := frappe.NewClientPool()
	clients.SetTriageEnricher(schema.MakeTriageEnricher(cache))
	return &Runtime{
		Config:  cfgMgr,
		Clients: clients,
		Stores:  state.NewPool(),
		Schema:  cache,
	}
}

// Close releases all pooled HTTP idle connections and SQLite WAL handles.
func (r *Runtime) Close() error {
	if r.Clients != nil {
		r.Clients.Close()
	}
	if r.Stores != nil {
		return r.Stores.Close()
	}
	return nil
}

// Invocation bundles resolved per-call handles pinned to one immutable Settings snapshot.
type Invocation struct {
	Settings config.Settings
	Client   *frappe.Client
	Store    *state.Store
	Engine   *engine.Engine
	Schema   *schema.Cache
}

// ResolveSettings returns current hot-reloaded Settings with any per-request HTTP auth applied.
func (r *Runtime) ResolveSettings(ctx context.Context) (config.Settings, error) {
	settings, err := r.Config.Current()
	if err != nil {
		return config.Settings{}, err
	}
	if ra, ok := ctx.Value(requestAuthContextKey{}).(requestAuth); ok {
		settings = settings.WithRequestAuth(ra.authorization, ra.site)
	}
	return settings, nil
}

// Resolve prepares a complete Invocation (reusing pooled HTTP keep-alive client and SQLite store).
func (r *Runtime) Resolve(ctx context.Context) (*Invocation, error) {
	settings, err := r.ResolveSettings(ctx)
	if err != nil {
		return nil, err
	}
	store, err := r.Stores.For(settings)
	if err != nil {
		return nil, err
	}
	client := r.Clients.For(settings)
	eng := engine.New(settings, client, store, r.Schema)
	return &Invocation{
		Settings: settings,
		Client:   client,
		Store:    store,
		Engine:   eng,
		Schema:   r.Schema,
	}, nil
}
