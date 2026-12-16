package schema

import (
	"container/list"
	"strings"
	"sync"
	"time"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
)

type cacheKey struct {
	url      string
	identity string
	doctype  string
}

type cacheEntry struct {
	key       cacheKey
	schema    map[string]any
	expiresAt time.Time
	elem      *list.Element
}

type catalogEntry struct {
	items     []CatalogItem
	expiresAt time.Time
}

type rolesEntry struct {
	roles     map[string]struct{}
	expiresAt time.Time
}

// CatalogItem represents one accessible DocType entry in the per-user discovery catalog.
type CatalogItem struct {
	DocType  string `json:"doctype"`
	Module   string `json:"module,omitempty"`
	LabelZH  string `json:"label_zh,omitempty"`
	IsTable  bool   `json:"is_table,omitempty"`
	ParentDT string `json:"parent_doctype,omitempty"`
}

// Cache holds bounded LRU+TTL DocType schemas, per-user DocType catalogs, and child->parent hints.
type Cache struct {
	mu           sync.Mutex
	entries      map[cacheKey]*cacheEntry
	lru          *list.List
	catalogs     map[string]*catalogEntry
	roles        map[string]*rolesEntry
	childParents map[string]map[string]map[string]struct{} // identity -> childDT -> set(parentDT)
}

func NewCache() *Cache {
	return &Cache{
		entries:      make(map[cacheKey]*cacheEntry),
		lru:          list.New(),
		catalogs:     make(map[string]*catalogEntry),
		roles:        make(map[string]*rolesEntry),
		childParents: make(map[string]map[string]map[string]struct{}),
	}
}

// Get retrieves a deep-copied cached schema if present and unexpired.
func (c *Cache) Get(settings config.Settings, doctype string) map[string]any {
	if settings.MetadataCacheTTL <= 0 {
		return nil
	}
	key := cacheKey{url: settings.ERPNextURL, identity: settings.Identity(), doctype: doctype}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[key]
	if !ok {
		return nil
	}
	if time.Now().After(ent.expiresAt) {
		c.lru.Remove(ent.elem)
		delete(c.entries, key)
		return nil
	}
	c.lru.MoveToFront(ent.elem)
	return deepCopyMap(ent.schema)
}

// Put caches a deep copy of schema with LRU eviction.
func (c *Cache) Put(settings config.Settings, doctype string, schema map[string]any) {
	if settings.MetadataCacheTTL <= 0 || schema == nil {
		return
	}
	key := cacheKey{url: settings.ERPNextURL, identity: settings.Identity(), doctype: doctype}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ent, ok := c.entries[key]; ok {
		ent.schema = deepCopyMap(schema)
		ent.expiresAt = time.Now().Add(settings.MetadataCacheTTL)
		c.lru.MoveToFront(ent.elem)
		return
	}
	ent := &cacheEntry{
		key:       key,
		schema:    deepCopyMap(schema),
		expiresAt: time.Now().Add(settings.MetadataCacheTTL),
	}
	ent.elem = c.lru.PushFront(ent)
	c.entries[key] = ent

	maxEntries := settings.MetadataCacheMaxEntries
	if maxEntries <= 0 {
		maxEntries = 256
	}
	for c.lru.Len() > maxEntries {
		back := c.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*cacheEntry)
		c.lru.Remove(back)
		delete(c.entries, old.key)
	}
}

// RecordChildParent records a discovered parent->child DocType relationship for 403 triage hints.
func (c *Cache) RecordChildParent(settings config.Settings, childDT, parentDT string) {
	if childDT == "" || parentDT == "" {
		return
	}
	id := settings.Identity()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.childParents[id] == nil {
		c.childParents[id] = make(map[string]map[string]struct{})
	}
	if c.childParents[id][childDT] == nil {
		c.childParents[id][childDT] = make(map[string]struct{})
	}
	c.childParents[id][childDT][parentDT] = struct{}{}
}

// ParentDocTypesFor returns known parent DocTypes for a child DocType.
func (c *Cache) ParentDocTypesFor(settings config.Settings, childDT string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	byChild := c.childParents[settings.Identity()]
	if byChild == nil {
		return nil
	}
	set := byChild[childDT]
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	return out
}

// InvalidateAfterWrite performs targeted cache invalidation after a mutation.
// Only schema-defining DocTypes clear all schemas for the target; normal document writes
// do not thrash unrelated metadata caches.
func (c *Cache) InvalidateAfterWrite(settings config.Settings, doctype string) {
	if doctype == "" {
		return
	}
	lower := strings.ToLower(doctype)
	switch lower {
	case "doctype", "custom field", "property setter", "custom docperm", "docperm", "role", "has role", "role profile", "translation":
		c.InvalidateTarget(settings)
	default:
		// Targeted single-DocType invalidation only if needed (business docs don't alter schema,
		// so only evict that DocType if cached and never flush the whole target cache).
		c.InvalidateDocType(settings, doctype)
	}
}

// InvalidateDocType evicts one DocType schema for this target identity.
func (c *Cache) InvalidateDocType(settings config.Settings, doctype string) {
	key := cacheKey{url: settings.ERPNextURL, identity: settings.Identity(), doctype: doctype}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ent, ok := c.entries[key]; ok {
		c.lru.Remove(ent.elem)
		delete(c.entries, key)
	}
}

// InvalidateTarget evicts all cached schemas, catalogs, and role caches for settings.
func (c *Cache) InvalidateTarget(settings config.Settings) {
	id := settings.Identity()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, ent := range c.entries {
		if k.url == settings.ERPNextURL && k.identity == id {
			c.lru.Remove(ent.elem)
			delete(c.entries, k)
		}
	}
	delete(c.catalogs, id)
	delete(c.roles, id)
}

// GetCatalog returns the cached accessible DocType catalog for settings if unexpired.
func (c *Cache) GetCatalog(settings config.Settings) ([]CatalogItem, bool) {
	if settings.MetadataCacheTTL <= 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.catalogs[settings.Identity()]
	if !ok || time.Now().After(ent.expiresAt) {
		delete(c.catalogs, settings.Identity())
		return nil, false
	}
	cp := make([]CatalogItem, len(ent.items))
	copy(cp, ent.items)
	return cp, true
}

// PutCatalog caches the user's accessible DocType catalog.
func (c *Cache) PutCatalog(settings config.Settings, items []CatalogItem) {
	if settings.MetadataCacheTTL <= 0 {
		return
	}
	cp := make([]CatalogItem, len(items))
	copy(cp, items)
	// Keep catalog slightly longer (min 5m or MetadataCacheTTL).
	ttl := settings.MetadataCacheTTL
	if ttl < 5*time.Minute {
		ttl = 5 * time.Minute
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.catalogs[settings.Identity()] = &catalogEntry{
		items:     cp,
		expiresAt: time.Now().Add(ttl),
	}
}

// GetRoles returns cached logged-in user roles if unexpired.
func (c *Cache) GetRoles(settings config.Settings) (map[string]struct{}, bool) {
	if settings.MetadataCacheTTL <= 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.roles[settings.Identity()]
	if !ok || time.Now().After(ent.expiresAt) {
		delete(c.roles, settings.Identity())
		return nil, false
	}
	out := make(map[string]struct{}, len(ent.roles))
	for r := range ent.roles {
		out[r] = struct{}{}
	}
	return out, true
}

// PutRoles caches the logged-in user's role set.
func (c *Cache) PutRoles(settings config.Settings, roles map[string]struct{}) {
	if settings.MetadataCacheTTL <= 0 {
		return
	}
	cp := make(map[string]struct{}, len(roles))
	for r := range roles {
		cp[r] = struct{}{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roles[settings.Identity()] = &rolesEntry{
		roles:     cp,
		expiresAt: time.Now().Add(settings.MetadataCacheTTL),
	}
}

// EntryCount returns the number of cached DocType schema entries.
func (c *Cache) EntryCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func deepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return deepCopyMap(x)
	case []any:
		cp := make([]any, len(x))
		for i, item := range x {
			cp[i] = deepCopyValue(item)
		}
		return cp
	case []string:
		cp := make([]string, len(x))
		copy(cp, x)
		return cp
	case []map[string]any:
		cp := make([]map[string]any, len(x))
		for i, item := range x {
			cp[i] = deepCopyMap(item)
		}
		return cp
	case map[string]string:
		cp := make(map[string]string, len(x))
		for k, val := range x {
			cp[k] = val
		}
		return cp
	default:
		return v
	}
}
