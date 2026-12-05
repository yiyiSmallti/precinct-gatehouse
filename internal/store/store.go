// Package store opens the local SQLite database (pure Go, no cgo) that holds
// issued tokens, usage records and the encrypted redaction vault.
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS tokens (
  id          TEXT PRIMARY KEY,
  name        TEXT NOT NULL,
  issued_at   INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL,
  scope       TEXT NOT NULL,
  revoked_at  INTEGER
);
CREATE TABLE IF NOT EXISTS usage (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  request_id        TEXT NOT NULL,
  ts                INTEGER NOT NULL,
  day               TEXT NOT NULL,
  token_id          TEXT NOT NULL,
  token_name        TEXT NOT NULL,
  requested_model   TEXT NOT NULL,
  model             TEXT NOT NULL,
  target            TEXT NOT NULL,
  prompt_tokens     INTEGER NOT NULL,
  completion_tokens INTEGER NOT NULL,
  cached_tokens     INTEGER NOT NULL DEFAULT 0,
  cost              REAL NOT NULL,
  status            INTEGER NOT NULL,
  latency_ms        INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS usage_token_day ON usage(token_id, day);
CREATE TABLE IF NOT EXISTS api_keys (
  id           TEXT PRIMARY KEY,
  name         TEXT NOT NULL,
  key_hash     TEXT NOT NULL UNIQUE,
  key_prefix   TEXT NOT NULL,
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL DEFAULT 0,
  enabled      INTEGER NOT NULL DEFAULT 1,
  models       TEXT NOT NULL DEFAULT '[]',
  groups       TEXT NOT NULL DEFAULT '[]',
  rpm          INTEGER NOT NULL DEFAULT 0,
  rpd          INTEGER NOT NULL DEFAULT 0,
  concurrency  INTEGER NOT NULL DEFAULT 0,
  note         TEXT NOT NULL DEFAULT '',
  last_used_at INTEGER NOT NULL DEFAULT 0,
  deleted_at   INTEGER
);
CREATE TABLE IF NOT EXISTS request_log (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  request_id        TEXT NOT NULL,
  ts                INTEGER NOT NULL,
  day               TEXT NOT NULL,
  key_id            TEXT NOT NULL DEFAULT '',
  key_name          TEXT NOT NULL DEFAULT '',
  protocol          TEXT NOT NULL DEFAULT '',
  client_ip         TEXT NOT NULL DEFAULT '',
  requested_model   TEXT NOT NULL DEFAULT '',
  model             TEXT NOT NULL DEFAULT '',
  status            INTEGER NOT NULL,
  error_code        TEXT NOT NULL DEFAULT '',
  stream            INTEGER NOT NULL DEFAULT 0,
  prompt_tokens     INTEGER NOT NULL DEFAULT 0,
  completion_tokens INTEGER NOT NULL DEFAULT 0,
  cached_tokens     INTEGER NOT NULL DEFAULT 0,
  latency_ms        INTEGER NOT NULL DEFAULT 0,
  ttft_ms           INTEGER NOT NULL DEFAULT 0,
  body_read_ms      INTEGER NOT NULL DEFAULT 0,
  request_bytes     INTEGER NOT NULL DEFAULT 0,
  admitted          INTEGER NOT NULL DEFAULT 0,
  redaction_mode    TEXT NOT NULL DEFAULT '',
  redaction_count   INTEGER NOT NULL DEFAULT 0,
  route_backend     TEXT NOT NULL DEFAULT '',
  route_reason      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS request_log_key_day ON request_log(key_id, day);
CREATE INDEX IF NOT EXISTS request_log_ts ON request_log(ts);
CREATE TABLE IF NOT EXISTS key_token_usage (
  key_id  TEXT NOT NULL,
  day     TEXT NOT NULL,
  tokens  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (key_id, day)
);
CREATE TABLE IF NOT EXISTS settings (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS admin_sessions (
  token_hash TEXT PRIMARY KEY,
  user TEXT NOT NULL,
  pass_hash TEXT NOT NULL,
  issued_at INTEGER NOT NULL,
  last_active_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_admin_sessions_expires_at ON admin_sessions(expires_at);
-- redaction vault (redaction.vault_persist): bucket is a keyed hash of the
-- user+session key, value is AES-256-GCM ciphertext; no plaintext is stored
CREATE TABLE IF NOT EXISTS vault_buckets (
  bucket  TEXT PRIMARY KEY,
  seen_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS vault_buckets_seen ON vault_buckets(seen_at);
CREATE TABLE IF NOT EXISTS vault_entries (
  bucket      TEXT NOT NULL,
  placeholder TEXT NOT NULL,
  value       BLOB NOT NULL,
  PRIMARY KEY (bucket, placeholder)
);
-- an entry always has a bucket row, so the TTL sweep reaches it even if the
-- writer's activity update failed
CREATE TRIGGER IF NOT EXISTS vault_entries_bucket AFTER INSERT ON vault_entries BEGIN
  INSERT OR IGNORE INTO vault_buckets(bucket, seen_at) VALUES (NEW.bucket, CAST(strftime('%s','now') AS INTEGER) * 1000);
END;
`

// Open opens (and migrates) <dataDir>/gatehouse.db.
func Open(dataDir string) (*sql.DB, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "gatehouse.db")
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var hadQuotaTable int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='key_token_usage'`).Scan(&hadQuotaTable); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if err := ensureColumn(db, "usage", "cached_tokens", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if err := ensureColumn(db, "request_log", "redaction_mode", "TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if err := ensureColumn(db, "request_log", "redaction_count", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if err := ensureColumn(db, "request_log", "route_backend", "TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if err := ensureColumn(db, "request_log", "route_reason", "TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if err := ensureColumn(db, "request_log", "body_read_ms", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if err := ensureColumn(db, "request_log", "request_bytes", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	for _, col := range []string{"tokens_daily", "tokens_monthly", "tokens_total"} {
		if err := ensureColumn(db, "api_keys", col, "INTEGER NOT NULL DEFAULT 0"); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate %s: %w", path, err)
		}
	}
	if err := ensureColumn(db, "api_keys", "key_enc", "TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if hadQuotaTable == 0 {
		// key_token_usage is the durable ledger behind token quotas; request_log
		// is pruned, so seed the ledger once from whatever history is left.
		if _, err := db.Exec(`INSERT OR IGNORE INTO key_token_usage(key_id, day, tokens)
			SELECT key_id, day, SUM(prompt_tokens + completion_tokens) FROM request_log
			WHERE key_id LIKE 'key\_%' ESCAPE '\' GROUP BY key_id, day`); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate %s: %w", path, err)
		}
	}
	return db, nil
}

func dsn(path string) string {
	return "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
}

// OpenRelaxed opens a second handle on the database Open already created and
// migrated, for the high-volume per-request telemetry writes (usage,
// request_log, the token ledger). It runs with synchronous=NORMAL, which in
// WAL mode skips the fsync of each commit: the database stays consistent
// after any crash and an application crash loses nothing, but a power loss
// or OS crash may drop the last commits made through this handle since the
// previous checkpoint. Security state (tokens, keys, sessions, the vault)
// keeps going through the fully synchronous handle from Open, whose next
// commit syncs the WAL and with it everything written here before.
func OpenRelaxed(dataDir string) (*sql.DB, error) {
	path := filepath.Join(dataDir, "gatehouse.db")
	db, err := sql.Open("sqlite", dsn(path)+"&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return db, nil
}

func ensureColumn(db *sql.DB, table, col, def string) error {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == col {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec("ALTER TABLE " + table + " ADD COLUMN " + col + " " + def)
	return err
}
