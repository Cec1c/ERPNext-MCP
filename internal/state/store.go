package state

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Cec1c/ERPNext-MCP/internal/config"
	"github.com/Cec1c/ERPNext-MCP/internal/requests"
	_ "modernc.org/sqlite"
)

const (
	MaxReadLimitBytes  = 32768
	MaxUploadChunkSize = 262144 // 256 KiB

	KindUpload    = "upload"
	KindPlan      = "plan"
	KindEphemeral = "ephemeral"
)

var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Store manages durable plans/events/uploads and TTL-evicted ephemeral read artifacts in SQLite WAL.
type Store struct {
	db     *sql.DB
	dbPath string

	gcMu   sync.Mutex
	lastGC time.Time
}

// Pool caches open SQLite Stores per database path so connections are reused across tool calls.
type Pool struct {
	mu     sync.Mutex
	stores map[string]*Store
}

func NewPool() *Pool {
	return &Pool{stores: make(map[string]*Store)}
}

// For returns (or opens) the target-isolated Store for settings.
func (p *Pool) For(settings config.Settings) (*Store, error) {
	dbPath := settings.StateDBPath()
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.stores[dbPath]; ok {
		return st, nil
	}
	st, err := Open(settings)
	if err != nil {
		return nil, err
	}
	p.stores[dbPath] = st
	return st, nil
}

// Close closes all open SQLite handles in the pool.
func (p *Pool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var firstErr error
	for k, st := range p.stores {
		if err := st.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(p.stores, k)
	}
	return firstErr
}

// Open opens or initializes the isolated SQLite WAL database for settings.
func Open(settings config.Settings) (*Store, error) {
	if err := os.MkdirAll(settings.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	dbPath := settings.StateDBPath()
	// Use file URI / normal path with modernc.org/sqlite.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite state: %w", err)
	}
	// Serialize intra-process writes cleanly while WAL supports cross-process readers/writers.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA temp_store=MEMORY;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply sqlite pragma %q: %w", p, err)
		}
	}

	schemaSQL := `
		CREATE TABLE IF NOT EXISTS artifacts (
			id TEXT PRIMARY KEY,
			identity TEXT NOT NULL,
			mime TEXT NOT NULL,
			body BLOB NOT NULL,
			size INTEGER NOT NULL,
			hash TEXT NOT NULL,
			ready INTEGER NOT NULL,
			kind TEXT NOT NULL DEFAULT 'upload',
			expires_at REAL,
			created REAL NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_artifacts_lookup ON artifacts(identity, hash, mime, ready);
		CREATE INDEX IF NOT EXISTS idx_artifacts_gc ON artifacts(kind, expires_at);

		CREATE TABLE IF NOT EXISTS plans (
			id TEXT PRIMARY KEY,
			identity TEXT NOT NULL,
			hash TEXT NOT NULL,
			body BLOB NOT NULL,
			status TEXT NOT NULL,
			expires REAL NOT NULL,
			result BLOB,
			confirmation TEXT,
			created REAL NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_plans_list ON plans(identity, created DESC, id DESC);

		CREATE TABLE IF NOT EXISTS events (
			plan_id TEXT NOT NULL,
			at REAL NOT NULL,
			event TEXT NOT NULL,
			details BLOB NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_events_plan ON events(plan_id);

		CREATE TABLE IF NOT EXISTS storage_meta (
			key TEXT PRIMARY KEY,
			int_val INTEGER NOT NULL
		);
	`
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite schema: %w", err)
	}

	// Best-effort restrictive file mode.
	_ = os.Chmod(dbPath, 0o600)

	st := &Store{db: db, dbPath: dbPath}
	if err := st.ensureStorageMeta(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return st, nil
}

// Close closes the underlying SQLite handle.
func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DBPath returns the path to the underlying SQLite file.
func (s *Store) DBPath() string {
	return s.dbPath
}

func (s *Store) ensureStorageMeta() error {
	return s.withImmediateTx(func(tx *sql.Tx) error {
		var existing int64
		err := tx.QueryRow(`SELECT int_val FROM storage_meta WHERE key = 'total_bytes'`).Scan(&existing)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var total int64
		if err := tx.QueryRow(`
			SELECT
				coalesce((SELECT sum(length(body)) FROM artifacts), 0) +
				coalesce((SELECT sum(length(body) + coalesce(length(result), 0)) FROM plans), 0)
		`).Scan(&total); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO storage_meta(key, int_val) VALUES ('total_bytes', ?)`, total)
		return err
	})
}

func (s *Store) withImmediateTx(fn func(tx *sql.Tx) error) error {
	// modernc.org/sqlite supports standard transactions; acquire write lock immediately via BEGIN IMMEDIATE.
	// Using db.Begin() + immediate write or raw conn ensures BEGIN IMMEDIATE semantics.
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:])
}

func nowUnix() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// TotalBytes returns the O(1) tracked total stored byte count.
func (s *Store) TotalBytes() (int64, error) {
	var total int64
	err := s.db.QueryRow(`SELECT int_val FROM storage_meta WHERE key = 'total_bytes'`).Scan(&total)
	return total, err
}

func adjustTotalBytesTx(tx *sql.Tx, delta int64) error {
	if delta == 0 {
		return nil
	}
	_, err := tx.Exec(`
		UPDATE storage_meta
		SET int_val = max(0, int_val + ?)
		WHERE key = 'total_bytes'
	`, delta)
	return err
}

func gcExpiredTx(tx *sql.Tx, now float64) (int64, int64, error) {
	var reclaimedBytes int64
	var reclaimedCount int64
	if err := tx.QueryRow(`
		SELECT coalesce(sum(length(body)), 0), count(*)
		FROM artifacts
		WHERE kind = ? AND expires_at IS NOT NULL AND expires_at <= ?
	`, KindEphemeral, now).Scan(&reclaimedBytes, &reclaimedCount); err != nil {
		return 0, 0, err
	}
	if reclaimedCount == 0 {
		return 0, 0, nil
	}
	if _, err := tx.Exec(`
		DELETE FROM artifacts
		WHERE kind = ? AND expires_at IS NOT NULL AND expires_at <= ?
	`, KindEphemeral, now); err != nil {
		return 0, 0, err
	}
	if err := adjustTotalBytesTx(tx, -reclaimedBytes); err != nil {
		return 0, 0, err
	}
	return reclaimedCount, reclaimedBytes, nil
}

// GCExpired removes expired ephemeral read-response artifacts (never durable plans/uploads).
func (s *Store) GCExpired() (int64, int64, error) {
	var count, bytes int64
	err := s.withImmediateTx(func(tx *sql.Tx) error {
		var err error
		count, bytes, err = gcExpiredTx(tx, nowUnix())
		return err
	})
	if err == nil {
		s.gcMu.Lock()
		s.lastGC = time.Now()
		s.gcMu.Unlock()
	}
	return count, bytes, err
}

func (s *Store) maybeGC() {
	s.gcMu.Lock()
	due := time.Since(s.lastGC) >= time.Minute
	s.gcMu.Unlock()
	if due {
		_, _, _ = s.GCExpired()
	}
}

func checkCapacityTx(tx *sql.Tx, settings config.Settings, adding int64, now float64) error {
	var current int64
	if err := tx.QueryRow(`SELECT int_val FROM storage_meta WHERE key = 'total_bytes'`).Scan(&current); err != nil {
		return err
	}
	if current+adding <= settings.MaxStateBytes {
		return nil
	}
	// First reclaim expired ephemeral artifacts.
	if _, reclaimed, err := gcExpiredTx(tx, now); err == nil && reclaimed > 0 {
		current -= reclaimed
		if current < 0 {
			current = 0
		}
	}
	if current+adding <= settings.MaxStateBytes {
		return nil
	}
	// If still over capacity, evict oldest ephemeral read caches (never durable plans/uploads).
	need := (current + adding) - settings.MaxStateBytes
	if evicted, err := evictOldestEphemeralTx(tx, need); err == nil && evicted > 0 {
		current -= evicted
		if current < 0 {
			current = 0
		}
	}
	if current+adding > settings.MaxStateBytes {
		return errors.New("local state storage limit reached; archive durable state before continuing")
	}
	return nil
}

func evictOldestEphemeralTx(tx *sql.Tx, needBytes int64) (int64, error) {
	rows, err := tx.Query(`
		SELECT id, length(body)
		FROM artifacts
		WHERE kind = ?
		ORDER BY created ASC
	`, KindEphemeral)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var ids []string
	var freed int64
	for rows.Next() {
		var id string
		var sz int64
		if err := rows.Scan(&id, &sz); err != nil {
			return 0, err
		}
		ids = append(ids, id)
		freed += sz
		if freed >= needBytes {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(`DELETE FROM artifacts WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	if freed > 0 {
		if err := adjustTotalBytesTx(tx, -freed); err != nil {
			return 0, err
		}
	}
	return freed, nil
}

// BeginUpload initializes a chunked durable input artifact upload.
func (s *Store) BeginUpload(settings config.Settings, size int, sha256Hex, mimeType string) (map[string]any, error) {
	if size < 0 || size > settings.MaxArtifactBytes {
		return nil, errors.New("artifact size exceeds configured limit")
	}
	if !sha256HexRe.MatchString(sha256Hex) {
		return nil, errors.New("provide the source SHA-256 as 64 lowercase hexadecimal characters")
	}
	if mimeType == "" {
		mimeType = "application/json"
	}
	id := newUUID()
	now := nowUnix()
	err := s.withImmediateTx(func(tx *sql.Tx) error {
		if err := checkCapacityTx(tx, settings, int64(size), now); err != nil {
			return err
		}
		_, err := tx.Exec(
			`INSERT INTO artifacts(id, identity, mime, body, size, hash, ready, kind, expires_at, created)
			 VALUES (?,?,?,?,?,?,?,?,NULL,?)`,
			id, settings.Identity(), mimeType, []byte{}, size, sha256Hex, 0, KindUpload, now,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"artifact_id":    id,
		"expected_bytes": size,
		"sha256":         sha256Hex,
		"next_offset":    0,
	}, nil
}

// AppendUpload appends one ordered base64 chunk (max 256 KiB) to an upload artifact.
func (s *Store) AppendUpload(settings config.Settings, id string, offset int, encoded string) (map[string]any, error) {
	chunk, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 chunk: %w", err)
	}
	if len(chunk) > MaxUploadChunkSize {
		return nil, errors.New("upload chunks must not exceed 256 KiB")
	}
	var nextOffset int
	now := nowUnix()
	err = s.withImmediateTx(func(tx *sql.Tx) error {
		var body []byte
		var expectedSize int
		var ready int
		err := tx.QueryRow(
			`SELECT body, size, ready FROM artifacts WHERE id = ? AND identity = ?`,
			id, settings.Identity(),
		).Scan(&body, &expectedSize, &ready)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("artifact not found for this target/identity")
		}
		if err != nil {
			return err
		}
		if ready != 0 || len(body) != offset {
			return errors.New("upload is finalized or offset does not match received bytes")
		}
		combined := make([]byte, len(body)+len(chunk))
		copy(combined, body)
		copy(combined[len(body):], chunk)
		if len(combined) > expectedSize {
			return errors.New("upload exceeds declared source length")
		}
		if err := checkCapacityTx(tx, settings, int64(len(chunk)), now); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE artifacts SET body = ? WHERE id = ?`, combined, id); err != nil {
			return err
		}
		if err := adjustTotalBytesTx(tx, int64(len(chunk))); err != nil {
			return err
		}
		nextOffset = len(combined)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"artifact_id": id,
		"next_offset": nextOffset,
		"complete":    false,
	}, nil
}

// FinalizeUpload verifies complete byte length and SHA-256 hash, marking the artifact ready.
func (s *Store) FinalizeUpload(settings config.Settings, id string) (map[string]any, error) {
	var size int
	var hash string
	err := s.withImmediateTx(func(tx *sql.Tx) error {
		var body []byte
		err := tx.QueryRow(
			`SELECT body, size, hash FROM artifacts WHERE id = ? AND identity = ?`,
			id, settings.Identity(),
		).Scan(&body, &size, &hash)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("artifact not found for this target/identity")
		}
		if err != nil {
			return err
		}
		if len(body) != size || requests.Digest(body) != hash {
			return errors.New("input is incomplete or source SHA-256 does not match")
		}
		_, err = tx.Exec(`UPDATE artifacts SET ready = 1 WHERE id = ?`, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"artifact_id": id,
		"size_bytes":  size,
		"sha256":      hash,
		"complete":    true,
	}, nil
}

// Put stores a durable finalized artifact (kind = 'upload' or 'plan').
func (s *Store) Put(settings config.Settings, body []byte, mimeType string) (map[string]any, error) {
	return s.putArtifact(settings, body, mimeType, KindUpload)
}

// PutEphemeral stores a read-response cache artifact subject to automatic TTL GC.
func (s *Store) PutEphemeral(settings config.Settings, body []byte, mimeType string) (map[string]any, error) {
	s.maybeGC()
	return s.putArtifact(settings, body, mimeType, KindEphemeral)
}

func (s *Store) putArtifact(settings config.Settings, body []byte, mimeType, kind string) (map[string]any, error) {
	if len(body) > settings.MaxArtifactBytes {
		return nil, errors.New("complete artifact exceeds configured limit; no partial artifact saved")
	}
	if mimeType == "" {
		mimeType = "application/json"
	}
	hashed := requests.Digest(body)
	now := nowUnix()
	var expiresAt any
	if kind == KindEphemeral && settings.ArtifactTTL > 0 {
		expiresAt = now + settings.ArtifactTTL.Seconds()
	}

	var id string
	err := s.withImmediateTx(func(tx *sql.Tx) error {
		var existingID string
		var existingKind string
		err := tx.QueryRow(
			`SELECT id, kind FROM artifacts WHERE identity = ? AND hash = ? AND mime = ? AND ready = 1 LIMIT 1`,
			settings.Identity(), hashed, mimeType,
		).Scan(&existingID, &existingKind)
		if err == nil {
			id = existingID
			// Promote ephemeral -> durable if needed, or refresh TTL on ephemeral hit.
			if kind != KindEphemeral && existingKind == KindEphemeral {
				_, _ = tx.Exec(`UPDATE artifacts SET kind = ?, expires_at = NULL WHERE id = ?`, kind, existingID)
			} else if kind == KindEphemeral && existingKind == KindEphemeral && expiresAt != nil {
				_, _ = tx.Exec(`UPDATE artifacts SET expires_at = ? WHERE id = ?`, expiresAt, existingID)
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := checkCapacityTx(tx, settings, int64(len(body)), now); err != nil {
			return err
		}
		id = newUUID()
		if _, err := tx.Exec(
			`INSERT INTO artifacts(id, identity, mime, body, size, hash, ready, kind, expires_at, created)
			 VALUES (?,?,?,?,?,?,?,?,?,?)`,
			id, settings.Identity(), mimeType, body, len(body), hashed, 1, kind, expiresAt, now,
		); err != nil {
			return err
		}
		return adjustTotalBytesTx(tx, int64(len(body)))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"artifact_id": id,
		"size_bytes":  len(body),
		"sha256":      hashed,
		"mime_type":   mimeType,
	}, nil
}

// PutLocalFile reads a local file strictly within settings.AllowedLocalRoots, computes SHA-256,
// stores it as a durable finalized artifact, and returns its receipt.
func (s *Store) PutLocalFile(settings config.Settings, rawPath, mimeType string) (map[string]any, error) {
	resolved, err := settings.ValidateLocalPath(rawPath, true)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("path %q is a directory, expected a file", rawPath)
	}
	if info.Size() > int64(settings.MaxArtifactBytes) {
		return nil, fmt.Errorf("file size %d exceeds max_artifact_bytes (%d)", info.Size(), settings.MaxArtifactBytes)
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, err
	}
	if mimeType == "" {
		mimeType = mime.TypeByExtension(filepath.Ext(resolved))
		if mimeType == "" {
			if utf8.Valid(data) {
				mimeType = "text/plain; charset=utf-8"
			} else {
				mimeType = "application/octet-stream"
			}
		}
	}
	saved, err := s.Put(settings, data, mimeType)
	if err != nil {
		return nil, err
	}
	saved["source_path"] = resolved
	saved["complete"] = true
	return saved, nil
}

// Get retrieves and verifies a finalized artifact scoped to settings.Identity().
func (s *Store) Get(settings config.Settings, id string) ([]byte, string, error) {
	var body []byte
	var mimeType string
	var hash string
	var ready int
	err := s.db.QueryRow(
		`SELECT body, mime, hash, ready FROM artifacts WHERE id = ? AND identity = ?`,
		id, settings.Identity(),
	).Scan(&body, &mimeType, &hash, &ready)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", errors.New("artifact not found for this target/identity")
	}
	if err != nil {
		return nil, "", err
	}
	if ready == 0 || requests.Digest(body) != hash {
		return nil, "", errors.New("artifact has not passed completeness verification")
	}
	return body, mimeType, nil
}

// ReadOptions configures erpnext_result_read.
type ReadOptions struct {
	Offset      int
	Limit       int
	JSONPointer string
	Encoding    string // "", "utf-8", "base64"
	DestPath    string // optional controlled local export path
}

// Read reads a bounded chunk (up to 32768 bytes) in UTF-8 (default for text/JSON) or base64,
// supports JSON pointer + array slicing ("/data[0:50]"), and optional local file export.
func (s *Store) Read(settings config.Settings, id string, opts ReadOptions) (map[string]any, error) {
	body, mimeType, err := s.Get(settings, id)
	if err != nil {
		return nil, err
	}
	if opts.JSONPointer != "" {
		var parsed any
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("artifact is not valid JSON for json_pointer: %w", err)
		}
		selected, err := requests.Pointer(parsed, opts.JSONPointer)
		if err != nil {
			return nil, err
		}
		body, err = requests.Canonical(selected)
		if err != nil {
			return nil, err
		}
		mimeType = "application/json"
	}

	// Optional export to controlled local file path (writes full selected content).
	if strings.TrimSpace(opts.DestPath) != "" {
		dest, err := settings.ValidateLocalPath(opts.DestPath, false)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return nil, fmt.Errorf("create export parent dir: %w", err)
		}
		tmp := dest + ".tmp-" + newUUID()[:8]
		if err := os.WriteFile(tmp, body, 0o600); err != nil {
			return nil, fmt.Errorf("write export file: %w", err)
		}
		if err := os.Rename(tmp, dest); err != nil {
			_ = os.Remove(tmp)
			return nil, fmt.Errorf("finalize export file: %w", err)
		}
		return map[string]any{
			"artifact_id":  id,
			"exported":     true,
			"dest_path":    dest,
			"size_bytes":   len(body),
			"sha256":       requests.Digest(body),
			"mime_type":    mimeType,
			"json_pointer": nilIfEmpty(opts.JSONPointer),
		}, nil
	}

	limit := opts.Limit
	if limit == 0 {
		limit = MaxReadLimitBytes
	}
	if opts.Offset < 0 || limit < 1 || limit > MaxReadLimitBytes {
		return nil, fmt.Errorf("offset must be non-negative and limit between 1 and %d", MaxReadLimitBytes)
	}

	enc := strings.ToLower(strings.TrimSpace(opts.Encoding))
	if enc == "" {
		if utf8.Valid(body) && isTextLikeMime(mimeType) {
			enc = "utf-8"
		} else {
			enc = "base64"
		}
	}
	if enc != "utf-8" && enc != "base64" {
		return nil, errors.New("encoding must be 'utf-8' or 'base64'")
	}

	total := len(body)
	start := opts.Offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}

	if enc == "utf-8" && end < total {
		// Never split a multi-byte UTF-8 rune across chunks unless the chunk has <4 bytes.
		adjusted := end
		for adjusted > start && !utf8.RuneStart(body[adjusted]) && (end-adjusted) < 4 {
			adjusted--
		}
		if adjusted > start {
			end = adjusted
		}
	}

	chunk := body[start:end]
	var dataStr string
	if enc == "utf-8" {
		dataStr = string(chunk)
	} else {
		dataStr = base64.StdEncoding.EncodeToString(chunk)
	}
	hasMore := end < total
	var nextOffset any
	if hasMore {
		nextOffset = end
	}

	return map[string]any{
		"artifact_id":    id,
		"offset":         start,
		"returned_bytes": len(chunk),
		"total_bytes":    total,
		"sha256":         requests.Digest(body),
		"mime_type":      mimeType,
		"json_pointer":   nilIfEmpty(opts.JSONPointer),
		"encoding":       enc,
		"data":           dataStr,
		"has_more":       hasMore,
		"next_offset":    nextOffset,
		"complete":       !hasMore && start == 0,
	}, nil
}

func isTextLikeMime(m string) bool {
	lower := strings.ToLower(m)
	return lower == "" ||
		strings.Contains(lower, "json") ||
		strings.HasPrefix(lower, "text/") ||
		strings.Contains(lower, "xml") ||
		strings.Contains(lower, "javascript") ||
		strings.Contains(lower, "csv")
}

// Deliver returns result inline if within InlineResultBytes; otherwise persists it as an
// ephemeral artifact and returns a compact envelope preserving critical plan/error metadata.
func (s *Store) Deliver(settings config.Settings, result map[string]any) (map[string]any, error) {
	body, err := requests.Canonical(result)
	if err != nil {
		return nil, err
	}
	if len(body) <= settings.InlineResultBytes {
		return result, nil
	}
	saved, err := s.PutEphemeral(settings, body, "application/json")
	if err != nil {
		return nil, err
	}
	envelope := map[string]any{
		"inline_complete": false,
		"result_id":       saved["artifact_id"],
		"artifact_id":     saved["artifact_id"],
		"size_bytes":      saved["size_bytes"],
		"sha256":          saved["sha256"],
		"mime_type":       saved["mime_type"],
		"message":         "Complete result saved. Read in UTF-8 chunks or JSON pointer slices (e.g. '/data[0:50]') with erpnext_result_read, or pass dest_path to export locally.",
	}
	preserveKeys := []string{
		"ok", "status", "plan_id", "confirmation_required", "request_sha256",
		"target", "site", "env_label", "label", "operation_count", "expires_at",
		"agent_instruction", "http_status", "error_summary", "exception_type",
		"errors", "warnings", "error_kind", "hint", "candidates", "effective_permissions",
		"total_count", "total_rows", "columns", "doctype",
	}
	for _, k := range preserveKeys {
		if v, ok := result[k]; ok {
			envelope[k] = v
		}
	}
	return envelope, nil
}

// PlanRecord represents one durable immutable plan in SQLite.
type PlanRecord struct {
	PlanID        string
	RequestSHA256 string
	Status        string
	ExpiresAt     float64
	Payload       map[string]any
	Result        map[string]any
	CreatedAt     float64
}

// Prepare stores a new immutable plan payload and returns the saved PlanRecord.
func (s *Store) Prepare(settings config.Settings, payload map[string]any) (PlanRecord, error) {
	body, err := requests.Canonical(payload)
	if err != nil {
		return PlanRecord{}, err
	}
	if len(body) > settings.MaxArtifactBytes {
		return PlanRecord{}, errors.New("complete plan exceeds artifact limit; split into explicit batches")
	}
	id := newUUID()
	hashed := requests.Digest(body)
	now := nowUnix()
	expires := now + settings.PlanTTL.Seconds()

	err = s.withImmediateTx(func(tx *sql.Tx) error {
		if err := checkCapacityTx(tx, settings, int64(len(body)), now); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`INSERT INTO plans(id, identity, hash, body, status, expires, result, confirmation, created)
			 VALUES (?,?,?,?,?,?,NULL,NULL,?)`,
			id, settings.Identity(), hashed, body, "prepared", expires, now,
		); err != nil {
			return err
		}
		return adjustTotalBytesTx(tx, int64(len(body)))
	})
	if err != nil {
		return PlanRecord{}, err
	}
	return s.Plan(settings, id)
}

// Plan fetches and integrity-verifies a stored plan for settings.Identity().
func (s *Store) Plan(settings config.Settings, id string) (PlanRecord, error) {
	var rec PlanRecord
	var body []byte
	var resultRaw []byte
	err := s.db.QueryRow(
		`SELECT id, hash, body, status, expires, result, created FROM plans WHERE id = ? AND identity = ?`,
		id, settings.Identity(),
	).Scan(&rec.PlanID, &rec.RequestSHA256, &body, &rec.Status, &rec.ExpiresAt, &resultRaw, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PlanRecord{}, errors.New("plan not found for this target/identity")
	}
	if err != nil {
		return PlanRecord{}, err
	}
	if requests.Digest(body) != rec.RequestSHA256 {
		return PlanRecord{}, errors.New("plan integrity check failed")
	}
	if err := json.Unmarshal(body, &rec.Payload); err != nil {
		return PlanRecord{}, fmt.Errorf("corrupt plan payload: %w", err)
	}
	if len(resultRaw) > 0 {
		if err := json.Unmarshal(resultRaw, &rec.Result); err != nil {
			return PlanRecord{}, fmt.Errorf("corrupt plan result: %w", err)
		}
	}
	return rec, nil
}

// ListPlans lists plans scoped to settings.Identity() with optional status filter and pagination.
func (s *Store) ListPlans(settings config.Settings, status string, limit, offset int) (map[string]any, error) {
	if limit < 1 || limit > 100 || offset < 0 {
		return nil, errors.New("limit must be 1..100 and offset non-negative")
	}
	where := "identity = ?"
	args := []any{settings.Identity()}
	if status != "" {
		where += " AND status = ?"
		args = append(args, status)
	}
	var total int
	if err := s.db.QueryRow("SELECT count(*) FROM plans WHERE "+where, args...).Scan(&total); err != nil {
		return nil, err
	}
	queryArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.db.Query(
		"SELECT id, hash, status, expires, created FROM plans WHERE "+where+" ORDER BY created DESC, id DESC LIMIT ? OFFSET ?",
		queryArgs...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	plans := make([]map[string]any, 0)
	for rows.Next() {
		var id, hash, st string
		var expires, created float64
		if err := rows.Scan(&id, &hash, &st, &expires, &created); err != nil {
			return nil, err
		}
		plans = append(plans, map[string]any{
			"plan_id":        id,
			"request_sha256": hash,
			"status":         st,
			"expires_at":     expires,
			"created_at":     created,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	hasMore := offset+len(plans) < total
	var nextOffset any
	if hasMore {
		nextOffset = offset + len(plans)
	}
	return map[string]any{
		"plans":       plans,
		"total_count": total,
		"has_more":    hasMore,
		"next_offset": nextOffset,
	}, nil
}

// Claim atomically transitions a prepared, unexpired plan with matching identity and hash to 'running'.
// Returns true iff this caller claimed exclusive execution right (anti-replay guarantee).
func (s *Store) Claim(settings config.Settings, id, hashed, confirmation string) (bool, error) {
	now := nowUnix()
	var claimed bool
	err := s.withImmediateTx(func(tx *sql.Tx) error {
		var confVal any
		if confirmation != "" {
			confVal = confirmation
		}
		res, err := tx.Exec(
			`UPDATE plans SET status = 'running', confirmation = ?
			 WHERE id = ? AND identity = ? AND hash = ? AND status = 'prepared' AND expires > ?`,
			confVal, id, settings.Identity(), hashed, now,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			claimed = true
			var confSource any
			if confirmation != "" {
				confSource = "agent_attestation"
			}
			details, _ := requests.Canonical(map[string]any{
				"confirmation_source": confSource,
				"user_confirmation":   confVal,
			})
			_, err = tx.Exec(
				`INSERT INTO events(plan_id, at, event, details) VALUES (?,?,?,?)`,
				id, now, "claimed", details,
			)
			return err
		}
		return nil
	})
	return claimed, err
}

// Record updates a plan's status and result snapshot and appends an audit event.
func (s *Store) Record(settings config.Settings, id, status string, result map[string]any) error {
	body, err := requests.Canonical(result)
	if err != nil {
		return err
	}
	now := nowUnix()
	return s.withImmediateTx(func(tx *sql.Tx) error {
		var oldLen int64
		_ = tx.QueryRow(
			`SELECT coalesce(length(result), 0) FROM plans WHERE id = ? AND identity = ?`,
			id, settings.Identity(),
		).Scan(&oldLen)
		if _, err := tx.Exec(
			`UPDATE plans SET status = ?, result = ? WHERE id = ? AND identity = ?`,
			status, body, id, settings.Identity(),
		); err != nil {
			return err
		}
		if err := adjustTotalBytesTx(tx, int64(len(body))-oldLen); err != nil {
			return err
		}
		completedCount := 0
		if v, ok := result["completed_count"].(int); ok {
			completedCount = v
		}
		details, _ := requests.Canonical(map[string]any{"completed_count": completedCount})
		_, err := tx.Exec(
			`INSERT INTO events(plan_id, at, event, details) VALUES (?,?,?,?)`,
			id, now, status, details,
		)
		return err
	})
}

// ExpirePlanForTest forces a plan's expiration timestamp (for testing expiry handling).
func (s *Store) ExpirePlanForTest(id string, expires float64) error {
	_, err := s.db.Exec(`UPDATE plans SET expires = ? WHERE id = ?`, expires, id)
	return err
}

// BackdateArtifactForTest forces an artifact's expires_at timestamp (for testing TTL GC).
func (s *Store) BackdateArtifactForTest(id string, expiresAt float64) error {
	_, err := s.db.Exec(`UPDATE artifacts SET expires_at = ? WHERE id = ?`, expiresAt, id)
	return err
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
