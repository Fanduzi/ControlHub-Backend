-- +goose Up

ALTER TABLE machine_principals
  ADD COLUMN owner_user_id BIGINT UNSIGNED NULL COMMENT 'Personal owner for self-issued tokens; NULL for administrator service principals; application-owned integrity',
  ADD KEY idx_machine_principals_owner (owner_user_id, created_at);

-- +goose Down

ALTER TABLE machine_principals
  DROP KEY idx_machine_principals_owner,
  DROP COLUMN owner_user_id;
