-- +goose Up
-- ControlHub v1.13.0: Operator curated avatar key and team online presence + deduplicated daily duration tracking.

ALTER TABLE users
    ADD COLUMN avatar_key VARCHAR(64) NOT NULL DEFAULT '' COMMENT 'Curated allowlisted avatar key or empty string for initials fallback' AFTER display_name;

CREATE TABLE IF NOT EXISTS user_presence_sessions (
    user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id',
    client_id VARCHAR(64) NOT NULL COMMENT 'Per-tab or per-device client identifier',
    os_label VARCHAR(32) NOT NULL DEFAULT '' COMMENT 'Client operating system label (e.g. macOS, Windows, Linux)',
    last_seen_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT 'UTC timestamp of most recent presence heartbeat',
    created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT 'UTC timestamp when session first reported presence',
    PRIMARY KEY (user_id, client_id),
    KEY idx_user_presence_sessions_last_seen (last_seen_at),
    CONSTRAINT fk_user_presence_sessions_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Active operator browser/client presence heartbeats';

CREATE TABLE IF NOT EXISTS user_presence_daily_minutes (
    user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id',
    activity_date DATE NOT NULL COMMENT 'UTC calendar date of operator activity',
    active_minutes INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Deduplicated active UTC minute count for the day',
    last_counted_bucket DATETIME NOT NULL COMMENT 'Most recent UTC minute bucket already counted for deduplication',
    updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3) COMMENT 'UTC timestamp of last activity update',
    PRIMARY KEY (user_id, activity_date),
    KEY idx_user_presence_daily_date (activity_date),
    CONSTRAINT fk_user_presence_daily_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Deduplicated per-user daily active presence duration in minutes';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v113_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v113_down()
BEGIN
    IF EXISTS (SELECT 1 FROM user_presence_daily_minutes LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop user_presence_daily_minutes while presence duration rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM users WHERE avatar_key <> '' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop users.avatar_key while non-default operator avatars exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v113_down();
DROP PROCEDURE guard_v113_down;

DROP TABLE IF EXISTS user_presence_daily_minutes;
DROP TABLE IF EXISTS user_presence_sessions;
ALTER TABLE users DROP COLUMN avatar_key;
