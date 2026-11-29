-- +goose Up
-- Link each admission to the terminal execution it paid for, so a charge can
-- be reconciled against a real execution row instead of standing alone.
ALTER TABLE personal_query_reservations
  ADD COLUMN execution_id BIGINT UNSIGNED NULL COMMENT 'Terminal execution this admission paid for; NULL when no execution was persisted',
  ADD KEY idx_personal_budget_execution (execution_id);

-- +goose Down
-- Drop the link only. Ownership, admission and row accounting keep their
-- pre-35 meaning, so rolling back this migration grants no new access.
ALTER TABLE personal_query_reservations
  DROP KEY idx_personal_budget_execution,
  DROP COLUMN execution_id;
