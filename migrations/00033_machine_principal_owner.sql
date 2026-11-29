-- +goose Up

ALTER TABLE machine_principals
  ADD COLUMN owner_user_id BIGINT UNSIGNED NULL COMMENT 'Personal owner for self-issued tokens; NULL for administrator service principals; application-owned integrity',
  ADD COLUMN owner_authorization_version BIGINT UNSIGNED NULL COMMENT 'Owner authorization_version captured at issue; a later deactivation or role change invalidates these tokens; NULL for service principals',
  ADD KEY idx_machine_principals_owner (owner_user_id, created_at);

-- +goose Down

ALTER TABLE machine_principals
  DROP KEY idx_machine_principals_owner,
  DROP COLUMN owner_authorization_version,
  DROP COLUMN owner_user_id;
