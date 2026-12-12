package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"overlaycas-go/internal/pgstore"
)

type mockRow struct {
	err  error
	vals []any
}

func (r mockRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i := range dest {
		if i < len(r.vals) {
			if s, ok := dest[i].(*string); ok {
				*s = r.vals[i].(string)
			}
		}
	}
	return nil
}

type mockDBTX struct {
	lastSQL  string
	lastArgs []any
	row      mockRow
}

func (m *mockDBTX) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	m.lastSQL = sql
	m.lastArgs = args
	return pgconn.NewCommandTag("DELETE 2"), nil
}

func (m *mockDBTX) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	m.lastSQL = sql
	m.lastArgs = args
	return nil, errors.New("mock query")
}

func (m *mockDBTX) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	m.lastSQL = sql
	m.lastArgs = args
	return m.row
}

func TestSqlcGeneratedQueriesContract(t *testing.T) {
	if !strings.Contains(pgstore.SchemaSQL, "CREATE TABLE IF NOT EXISTS reader_pins") {
		t.Fatalf("embedded schema.sql missing reader_pins")
	}

	ctx := context.Background()
	db := &mockDBTX{row: mockRow{vals: []any{"main"}}}
	q := pgstore.New(db)

	// Verify CAS update query succeeds when returning branch name
	got, err := q.UpdateBranchHeadCAS(ctx, pgstore.UpdateBranchHeadCASParams{
		Name: "main", HeadCommit: "c2", HeadCommit_2: "c1",
	})
	if err != nil || got != "main" {
		t.Fatalf("expected CAS update success, got name=%q err=%v", got, err)
	}
	if !strings.Contains(db.lastSQL, "WHERE name = $1 AND head_commit = $3") {
		t.Fatalf("unexpected CAS SQL: %s", db.lastSQL)
	}

	// Verify CAS conflict detection on ErrNoRows
	db.row = mockRow{err: pgx.ErrNoRows}
	st := &pgstore.PGMetaStore{Queries: q}
	if err := st.UpdateBranchHeadCAS(ctx, "main", "c3", "stale"); !errors.Is(err, pgstore.ErrConflict) {
		t.Fatalf("expected ErrConflict on pgx.ErrNoRows, got %v", err)
	}

	// Verify Pin TTL upsert and PurgeExpiredReaderPins
	if err := q.UpsertReaderPin(ctx, pgstore.UpsertReaderPinParams{
		PinID: "p1", CommitHash: "c2", PackIds: []string{"pk1"},
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Minute), Valid: true},
	}); err != nil {
		t.Fatalf("upsert pin: %v", err)
	}
	n, err := q.PurgeExpiredReaderPins(ctx)
	if err != nil || n != 2 {
		t.Fatalf("expected 2 purged rows from mock, got n=%d err=%v", n, err)
	}
}
