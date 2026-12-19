package croncheckpoint

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestRunBatchedCompletesAndSavesPerBatch(t *testing.T) {
	store := NewMemoryStore()
	items := []int64{10, 20, 30, 40, 50}
	var seen []int64

	res, err := RunBatched(
		context.Background(),
		store,
		RunConfig{JobName: "sync-domains", BatchSize: 2, DisableSignals: true},
		func(_ context.Context, st State, limit int) (Batch[int64], error) {
			var out []int64
			for _, id := range items {
				if id > st.CursorID {
					out = append(out, id)
					if len(out) == limit {
						break
					}
				}
			}
			if len(out) == 0 {
				return Batch[int64]{}, nil
			}
			return Batch[int64]{Items: out, NextCursorID: out[len(out)-1]}, nil
		},
		func(_ context.Context, batch []int64, st *State) error {
			seen = append(seen, batch...)
			st.Metadata = json.RawMessage(`{"last_batch":true}`)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("RunBatched: %v", err)
	}
	if !res.Completed || res.StopReason != StopCompleted {
		t.Fatalf("expected completed, got %+v", res)
	}
	if res.Batches != 3 || res.Processed != 5 || res.State.ProcessedTotal != 5 || res.State.CursorID != 50 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if store.SaveCount() != 3 {
		t.Fatalf("expected 3 per-batch saves, got %d", store.SaveCount())
	}
	if len(seen) != 5 {
		t.Fatalf("expected 5 processed items, got %v", seen)
	}
}

func TestRunBatchedResumeAfterCrashZeroRedo(t *testing.T) {
	store := NewMemoryStore()
	items := []int64{1, 2, 3, 4, 5, 6}
	var processed []int64

	nextFn := func(_ context.Context, st State, limit int) (Batch[int64], error) {
		var out []int64
		for _, id := range items {
			if id > st.CursorID {
				out = append(out, id)
				if len(out) == limit {
					break
				}
			}
		}
		if len(out) == 0 {
			return Batch[int64]{}, nil
		}
		return Batch[int64]{Items: out, NextCursorID: out[len(out)-1]}, nil
	}

	// Run 1: fail on batch 2 (items 3,4) to simulate a crash.
	batchNum := 0
	res1, err := RunBatched(
		context.Background(),
		store,
		RunConfig{JobName: "reextract", BatchSize: 2, DisableSignals: true},
		nextFn,
		func(_ context.Context, batch []int64, _ *State) error {
			batchNum++
			if batchNum == 2 {
				return errors.New("simulated crash")
			}
			processed = append(processed, batch...)
			return nil
		},
	)
	if err == nil {
		t.Fatal("expected simulated crash error")
	}
	if res1.Batches != 1 || res1.State.CursorID != 2 || res1.State.ProcessedTotal != 2 {
		t.Fatalf("unexpected state after crash: %+v", res1)
	}

	// Run 2: resume from durable checkpoint; items 1 and 2 must NOT be redone.
	res2, err := RunBatched(
		context.Background(),
		store,
		RunConfig{JobName: "reextract", BatchSize: 2, DisableSignals: true},
		nextFn,
		func(_ context.Context, batch []int64, _ *State) error {
			processed = append(processed, batch...)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("resume RunBatched: %v", err)
	}
	if !res2.Completed || res2.Processed != 4 || res2.State.ProcessedTotal != 6 || res2.State.CursorID != 6 {
		t.Fatalf("unexpected resume result: %+v", res2)
	}
	want := []int64{1, 2, 3, 4, 5, 6}
	if len(processed) != len(want) {
		t.Fatalf("expected %v, got %v", want, processed)
	}
	for i := range want {
		if processed[i] != want[i] {
			t.Fatalf("zero-redo violated: want %v, got %v", want, processed)
		}
	}
}

func TestRunBatchedGracefulSIGTERMDrain(t *testing.T) {
	store := NewMemoryStore()
	sigCh := make(chan os.Signal, 1)
	inBatch := make(chan struct{})
	releaseBatch := make(chan struct{})

	var processed []int64
	go func() {
		<-inBatch
		sigCh <- syscall.SIGTERM
		time.Sleep(15 * time.Millisecond)
		close(releaseBatch)
	}()

	res, err := RunBatched(
		context.Background(),
		store,
		RunConfig{
			JobName:        "drain-job",
			BatchSize:      2,
			StopDrain:      2 * time.Second,
			DisableSignals: true,
			SignalCh:       sigCh,
		},
		func(_ context.Context, st State, limit int) (Batch[int64], error) {
			start := st.CursorID + 1
			return Batch[int64]{Items: []int64{start, start + 1}, NextCursorID: start + 1}, nil
		},
		func(_ context.Context, batch []int64, _ *State) error {
			close(inBatch)
			<-releaseBatch
			processed = append(processed, batch...)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("expected clean signal drain, got err: %v", err)
	}
	if res.Completed || res.StopReason != StopSignal {
		t.Fatalf("expected StopSignal, got %+v", res)
	}
	if res.Batches != 1 || res.State.CursorID != 2 || res.State.ProcessedTotal != 2 {
		t.Fatalf("in-flight batch should have committed cleanly: %+v", res)
	}
	if len(processed) != 2 {
		t.Fatalf("expected 2 items processed, got %v", processed)
	}
}

func TestRunBatchedSIGTERMDrainTimeoutRollsBackBatch(t *testing.T) {
	store := NewMemoryStore()
	sigCh := make(chan os.Signal, 1)
	inBatch := make(chan struct{})

	go func() {
		<-inBatch
		sigCh <- syscall.SIGTERM
	}()

	res, err := RunBatched(
		context.Background(),
		store,
		RunConfig{
			JobName:        "stuck-job",
			BatchSize:      2,
			StopDrain:      30 * time.Millisecond,
			DisableSignals: true,
			SignalCh:       sigCh,
		},
		func(_ context.Context, _ State, _ int) (Batch[int64], error) {
			return Batch[int64]{Items: []int64{1, 2}, NextCursorID: 2}, nil
		},
		func(ctx context.Context, _ []int64, _ *State) error {
			close(inBatch)
			<-ctx.Done()
			return ctx.Err()
		},
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded when drain expires, got %v", err)
	}
	if res.StopReason != StopSignal || store.SaveCount() != 0 {
		t.Fatalf("timed-out batch must not commit checkpoint: res=%+v saves=%d", res, store.SaveCount())
	}
}

func TestRunBatchedMaxBatches(t *testing.T) {
	store := NewMemoryStore()
	res, err := RunBatched(
		context.Background(),
		store,
		RunConfig{JobName: "capped", BatchSize: 1, MaxBatches: 2, DisableSignals: true},
		func(_ context.Context, st State, _ int) (Batch[int64], error) {
			next := st.CursorID + 1
			return Batch[int64]{Items: []int64{next}, NextCursorID: next}, nil
		},
		func(_ context.Context, _ []int64, _ *State) error { return nil },
	)
	if err != nil {
		t.Fatalf("RunBatched: %v", err)
	}
	if res.Completed || res.StopReason != StopMaxBatches || res.Batches != 2 || res.State.CursorID != 2 {
		t.Fatalf("unexpected MaxBatches result: %+v", res)
	}
}

// --- Minimal database/sql mock driver for PostgresStore unit tests ---

type mockSQLState struct {
	mu      sync.Mutex
	execs   []string
	args    [][]driver.NamedValue
	row     []driver.Value
	noRows  bool
	execErr error
}

type mockDriver struct{ state *mockSQLState }
type mockConn struct{ state *mockSQLState }
type mockRows struct {
	cols []string
	row  []driver.Value
	done bool
}

func (d *mockDriver) Open(string) (driver.Conn, error) { return &mockConn{state: d.state}, nil }
func (c *mockConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (c *mockConn) Close() error              { return nil }
func (c *mockConn) Begin() (driver.Tx, error) { return nil, errors.New("not implemented") }

func (c *mockConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.execs = append(c.state.execs, query)
	c.state.args = append(c.state.args, args)
	if c.state.execErr != nil {
		return nil, c.state.execErr
	}
	return driver.RowsAffected(1), nil
}

func (c *mockConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.execs = append(c.state.execs, query)
	c.state.args = append(c.state.args, args)
	if c.state.noRows {
		return &mockRows{cols: []string{"job_name", "cursor_id", "cursor_key", "processed_total", "metadata", "updated_at"}, done: true}, nil
	}
	return &mockRows{
		cols: []string{"job_name", "cursor_id", "cursor_key", "processed_total", "metadata", "updated_at"},
		row:  c.state.row,
	}, nil
}

func (r *mockRows) Columns() []string { return r.cols }
func (r *mockRows) Close() error      { return nil }
func (r *mockRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	copy(dest, r.row)
	r.done = true
	return nil
}

func openMockSQL(t *testing.T, st *mockSQLState) *sql.DB {
	t.Helper()
	name := "croncheckpoint_mock_" + strings.ReplaceAll(t.Name(), "/", "_")
	sql.Register(name, &mockDriver{state: st})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPostgresStoreSQLOperations(t *testing.T) {
	now := time.Date(2026, 12, 19, 21, 0, 0, 0, time.UTC)
	mst := &mockSQLState{noRows: true}
	db := openMockSQL(t, mst)

	ps, err := NewPostgresStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if !strings.Contains(mst.execs[0], "CREATE TABLE IF NOT EXISTS capture_job_checkpoint") {
		t.Fatalf("unexpected DDL: %s", mst.execs[0])
	}

	// Load missing row -> (State{}, false, nil)
	_, found, err := ps.Load(context.Background(), "capture-pointer-sync")
	if err != nil || found {
		t.Fatalf("expected not found, got found=%v err=%v", found, err)
	}

	// Save atomic upsert with empty metadata defaults to {}.
	if err := ps.Save(context.Background(), State{
		JobName:        "capture-pointer-sync",
		CursorID:       4200,
		CursorKey:      "example.com",
		ProcessedTotal: 1500,
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	saveQuery := mst.execs[len(mst.execs)-1]
	if !strings.Contains(saveQuery, "ON CONFLICT (job_name) DO UPDATE") {
		t.Fatalf("expected upsert query, got: %s", saveQuery)
	}
	saveArgs := mst.args[len(mst.args)-1]
	if len(saveArgs) != 5 || saveArgs[4].Value != "{}" {
		t.Fatalf("expected default '{}' JSONB metadata, got %+v", saveArgs)
	}

	// Load existing row.
	mst.noRows = false
	mst.row = []driver.Value{"capture-pointer-sync", int64(4200), "example.com", int64(1500), []byte(`{"upserted":99}`), now}
	got, found, err := ps.Load(context.Background(), "capture-pointer-sync")
	if err != nil || !found {
		t.Fatalf("Load hit failed: found=%v err=%v", found, err)
	}
	if got.CursorID != 4200 || got.CursorKey != "example.com" || got.ProcessedTotal != 1500 || string(got.Metadata) != `{"upserted":99}` {
		t.Fatalf("unexpected loaded state: %+v", got)
	}

	// Reject invalid table names.
	if _, err := NewPostgresStore(db, WithTable("capture_job_checkpoint; DROP TABLE domains")); err == nil {
		t.Fatal("expected invalid table name to be rejected")
	}
}
