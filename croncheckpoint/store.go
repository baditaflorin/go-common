package croncheckpoint

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// DefaultTable matches DomainScope's 477_capture_job_checkpoint.sql migration.
const DefaultTable = "capture_job_checkpoint"

// SchemaSQL matches 477_capture_job_checkpoint.sql so cron CLIs can ensure the
// additive checkpoint table exists idempotently before reading or writing.
const SchemaSQL = `CREATE TABLE IF NOT EXISTS capture_job_checkpoint (
    job_name         TEXT        NOT NULL PRIMARY KEY,
    cursor_id        BIGINT      NOT NULL DEFAULT 0,
    cursor_key       TEXT        NOT NULL DEFAULT '',
    processed_total  BIGINT      NOT NULL DEFAULT 0,
    metadata         JSONB       NOT NULL DEFAULT '{}'::jsonb,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
)`

var validTableNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)?$`)

// State is the durable progress record for one restart-safe cron job.
type State struct {
	JobName        string
	CursorID       int64
	CursorKey      string
	ProcessedTotal int64
	Metadata       json.RawMessage
	UpdatedAt      time.Time
}

// Clone returns a deep copy of State so callers can mutate Metadata safely.
func (s State) Clone() State {
	out := s
	if len(s.Metadata) > 0 {
		out.Metadata = append(json.RawMessage(nil), s.Metadata...)
	}
	return out
}

// Store persists restart-safe cron job checkpoints.
type Store interface {
	Load(ctx context.Context, jobName string) (State, bool, error)
	Save(ctx context.Context, st State) error
}

// PostgresOption configures a PostgresStore.
type PostgresOption func(*PostgresStore) error

// WithTable overrides the default capture_job_checkpoint table name.
// The name must be a valid unquoted SQL identifier (optionally schema-qualified).
func WithTable(name string) PostgresOption {
	return func(s *PostgresStore) error {
		name = strings.TrimSpace(name)
		if !validTableNameRE.MatchString(name) {
			return fmt.Errorf("croncheckpoint: invalid table name %q", name)
		}
		s.table = name
		return nil
	}
}

// PostgresStore stores job checkpoints in Postgres (default: capture_job_checkpoint).
type PostgresStore struct {
	db    *sql.DB
	table string
}

// NewPostgresStore wraps db for checkpoint reads and writes.
func NewPostgresStore(db *sql.DB, opts ...PostgresOption) (*PostgresStore, error) {
	if db == nil {
		return nil, errors.New("croncheckpoint: nil db")
	}
	s := &PostgresStore{db: db, table: DefaultTable}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(s); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Table returns the configured Postgres table name.
func (s *PostgresStore) Table() string {
	if s == nil || s.table == "" {
		return DefaultTable
	}
	return s.table
}

// EnsureSchema creates the checkpoint table idempotently if it does not exist.
func (s *PostgresStore) EnsureSchema(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errors.New("croncheckpoint: nil db")
	}
	ddl := SchemaSQL
	if s.table != DefaultTable {
		ddl = strings.Replace(SchemaSQL, DefaultTable, s.table, 1)
	}
	_, err := s.db.ExecContext(ctx, ddl)
	return err
}

// Load fetches the saved checkpoint for jobName.
// Returns (State{}, false, nil) when no row exists yet.
func (s *PostgresStore) Load(ctx context.Context, jobName string) (State, bool, error) {
	if s == nil || s.db == nil {
		return State{}, false, errors.New("croncheckpoint: nil db")
	}
	jobName = strings.TrimSpace(jobName)
	if jobName == "" {
		return State{}, false, errors.New("croncheckpoint: empty job_name")
	}
	query := fmt.Sprintf(
		"SELECT job_name, cursor_id, cursor_key, processed_total, metadata, updated_at FROM %s WHERE job_name = $1",
		s.Table(),
	)
	var st State
	var meta []byte
	err := s.db.QueryRowContext(ctx, query, jobName).Scan(
		&st.JobName,
		&st.CursorID,
		&st.CursorKey,
		&st.ProcessedTotal,
		&meta,
		&st.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, fmt.Errorf("load cron checkpoint %q: %w", jobName, err)
	}
	if len(meta) > 0 {
		st.Metadata = append(json.RawMessage(nil), meta...)
	}
	return st, true, nil
}

// Save atomically upserts a job checkpoint row.
func (s *PostgresStore) Save(ctx context.Context, st State) error {
	if s == nil || s.db == nil {
		return errors.New("croncheckpoint: nil db")
	}
	st.JobName = strings.TrimSpace(st.JobName)
	if st.JobName == "" {
		return errors.New("croncheckpoint: empty job_name")
	}
	meta := st.Metadata
	if len(meta) == 0 {
		meta = json.RawMessage("{}")
	} else if !json.Valid(meta) {
		return errors.New("croncheckpoint: metadata is not valid JSON")
	}
	query := fmt.Sprintf(`INSERT INTO %s (job_name, cursor_id, cursor_key, processed_total, metadata, updated_at)
VALUES ($1, $2, $3, $4, $5::jsonb, now())
ON CONFLICT (job_name) DO UPDATE SET
    cursor_id = EXCLUDED.cursor_id,
    cursor_key = EXCLUDED.cursor_key,
    processed_total = EXCLUDED.processed_total,
    metadata = EXCLUDED.metadata,
    updated_at = now()`, s.Table())
	_, err := s.db.ExecContext(ctx, query,
		st.JobName,
		st.CursorID,
		st.CursorKey,
		st.ProcessedTotal,
		string(meta),
	)
	if err != nil {
		return fmt.Errorf("save cron checkpoint %q: %w", st.JobName, err)
	}
	return nil
}

// MemoryStore is a concurrency-safe in-memory Store for unit tests and dry runs.
type MemoryStore struct {
	mu     sync.RWMutex
	states map[string]State
	saves  int
}

// NewMemoryStore creates an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{states: make(map[string]State)}
}

// Load fetches the saved checkpoint for jobName.
func (m *MemoryStore) Load(ctx context.Context, jobName string) (State, bool, error) {
	if err := ctx.Err(); err != nil {
		return State{}, false, err
	}
	jobName = strings.TrimSpace(jobName)
	if jobName == "" {
		return State{}, false, errors.New("croncheckpoint: empty job_name")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	st, ok := m.states[jobName]
	if !ok {
		return State{}, false, nil
	}
	return st.Clone(), true, nil
}

// Save atomically upserts st in memory.
func (m *MemoryStore) Save(ctx context.Context, st State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	st.JobName = strings.TrimSpace(st.JobName)
	if st.JobName == "" {
		return errors.New("croncheckpoint: empty job_name")
	}
	if len(st.Metadata) == 0 {
		st.Metadata = json.RawMessage("{}")
	} else if !json.Valid(st.Metadata) {
		return errors.New("croncheckpoint: metadata is not valid JSON")
	}
	st.UpdatedAt = time.Now().UTC()
	m.mu.Lock()
	m.states[st.JobName] = st.Clone()
	m.saves++
	m.mu.Unlock()
	return nil
}

// SaveCount returns the number of successful Save calls (useful in tests).
func (m *MemoryStore) SaveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.saves
}
