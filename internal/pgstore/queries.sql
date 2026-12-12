-- name: CreateBranchIfAbsent :exec
INSERT INTO branches (name, head_commit, updated_at)
VALUES ($1, $2, NOW())
ON CONFLICT (name) DO NOTHING;

-- name: GetBranch :one
SELECT name, head_commit, updated_at
FROM branches
WHERE name = $1;

-- name: ListBranches :many
SELECT name, head_commit, updated_at
FROM branches
ORDER BY name;

-- name: UpdateBranchHeadCAS :one
UPDATE branches
SET head_commit = $2, updated_at = NOW()
WHERE name = $1 AND head_commit = $3
RETURNING name;

-- name: UpsertBranchHead :exec
INSERT INTO branches (name, head_commit, updated_at)
VALUES ($1, $2, NOW())
ON CONFLICT (name) DO UPDATE SET head_commit = EXCLUDED.head_commit, updated_at = NOW();

-- name: InsertCommit :exec
INSERT INTO commits (commit_hash, parent_hashes, manifest_key)
VALUES ($1, $2, $3)
ON CONFLICT (commit_hash) DO NOTHING;

-- name: GetCommit :one
SELECT commit_hash, parent_hashes, manifest_key, created_at
FROM commits
WHERE commit_hash = $1;

-- name: UpsertPack :exec
INSERT INTO packs (pack_id, object_key, size_bytes, encrypted)
VALUES ($1, $2, $3, $4)
ON CONFLICT (pack_id) DO NOTHING;

-- name: ListPacks :many
SELECT pack_id, object_key, size_bytes, encrypted, created_at
FROM packs
ORDER BY pack_id;

-- name: DeletePack :exec
DELETE FROM packs
WHERE pack_id = $1;

-- name: UpsertReaderPin :exec
INSERT INTO reader_pins (pin_id, commit_hash, pack_ids, expires_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (pin_id) DO UPDATE
SET commit_hash = EXCLUDED.commit_hash,
    pack_ids = EXCLUDED.pack_ids,
    expires_at = EXCLUDED.expires_at;

-- name: RenewReaderPin :one
UPDATE reader_pins
SET expires_at = $2
WHERE pin_id = $1
RETURNING pin_id, commit_hash, pack_ids, expires_at;

-- name: DeleteReaderPin :exec
DELETE FROM reader_pins
WHERE pin_id = $1;

-- name: ListActiveReaderPins :many
SELECT pin_id, commit_hash, pack_ids, expires_at
FROM reader_pins
WHERE expires_at > NOW()
ORDER BY pin_id;

-- name: PurgeExpiredReaderPins :execrows
DELETE FROM reader_pins
WHERE expires_at <= NOW();
