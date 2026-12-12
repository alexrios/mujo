package pgstore

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"mujo/internal/metrics"
)

//go:embed schema.sql
var SchemaSQL string

var ErrConflict = errors.New("branch head CAS conflict")

// PGMetaStore is the PostgreSQL metadata store backed by pgxpool.Pool and
// sqlc-generated Queries (internal/pgstore/queries.sql.go).
type PGMetaStore struct {
	Pool    *pgxpool.Pool
	Queries *Queries
}

func Open(ctx context.Context, dsn string) (*PGMetaStore, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("pgxpool.New: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("pg ping: %w", err)
	}
	st := &PGMetaStore{Pool: pool, Queries: New(pool)}
	if err := st.EnsureSchema(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return st, nil
}

func (s *PGMetaStore) Close() {
	if s.Pool != nil {
		s.Pool.Close()
	}
}

func (s *PGMetaStore) EnsureSchema(ctx context.Context) error {
	_, err := s.Pool.Exec(ctx, SchemaSQL)
	return err
}

func (s *PGMetaStore) UpdateBranchHeadCAS(ctx context.Context, branch, newHead, expectedOldHead string) error {
	if expectedOldHead == "" {
		return s.Queries.UpsertBranchHead(ctx, UpsertBranchHeadParams{
			Name:       branch,
			HeadCommit: newHead,
		})
	}
	_, err := s.Queries.UpdateBranchHeadCAS(ctx, UpdateBranchHeadCASParams{
		Name:         branch,
		HeadCommit:   newHead,
		HeadCommit_2: expectedOldHead,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		metrics.RecordCASConflict(ctx)
		return fmt.Errorf("%w: branch %q head != %q", ErrConflict, branch, expectedOldHead)
	}
	return err
}

func (s *PGMetaStore) RecordCommit(ctx context.Context, commitHash string, parents []string, manifestKey string) error {
	if parents == nil {
		parents = []string{}
	}
	return s.Queries.InsertCommit(ctx, InsertCommitParams{
		CommitHash:   commitHash,
		ParentHashes: parents,
		ManifestKey:  manifestKey,
	})
}

func (s *PGMetaStore) RecordPack(ctx context.Context, packID, objectKey string, sizeBytes int64, encrypted bool) error {
	return s.Queries.UpsertPack(ctx, UpsertPackParams{
		PackID:    packID,
		ObjectKey: objectKey,
		SizeBytes: sizeBytes,
		Encrypted: encrypted,
	})
}

func (s *PGMetaStore) Pin(ctx context.Context, pinID, commitHash string, packIDs []string, ttl time.Duration) error {
	if packIDs == nil {
		packIDs = []string{}
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return s.Queries.UpsertReaderPin(ctx, UpsertReaderPinParams{
		PinID:      pinID,
		CommitHash: commitHash,
		PackIds:    packIDs,
		ExpiresAt:  pgtype.Timestamptz{Time: time.Now().UTC().Add(ttl), Valid: true},
	})
}

func (s *PGMetaStore) RenewPin(ctx context.Context, pinID string, ttl time.Duration) (RenewReaderPinRow, error) {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return s.Queries.RenewReaderPin(ctx, RenewReaderPinParams{
		PinID:     pinID,
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().UTC().Add(ttl), Valid: true},
	})
}

func (s *PGMetaStore) Unpin(ctx context.Context, pinID string) error {
	return s.Queries.DeleteReaderPin(ctx, pinID)
}

func (s *PGMetaStore) PurgeExpiredPins(ctx context.Context) (int64, error) {
	return s.Queries.PurgeExpiredReaderPins(ctx)
}
