-- +goose Up
CREATE INDEX idx_audit_created
  ON audit_events (created_at, id);

CREATE INDEX idx_audit_target_created
  ON audit_events (target_resource_id, created_at, id);

CREATE INDEX idx_claims_target_exec_claimed
  ON query_execution_claims (target_resource_id, execution_id, claimed_at);

-- +goose Down
DROP INDEX idx_claims_target_exec_claimed ON query_execution_claims;
DROP INDEX idx_audit_target_created ON audit_events;
DROP INDEX idx_audit_created ON audit_events;
