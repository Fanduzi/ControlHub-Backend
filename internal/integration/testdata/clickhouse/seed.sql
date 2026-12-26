CREATE DATABASE g2 ENGINE = Atomic;
CREATE TABLE g2.sample UUID 'cb200000-0000-4000-8000-000000000001'
(id UInt32, title Nullable(String), secret Nullable(String)) ENGINE = MergeTree ORDER BY id;
INSERT INTO g2.sample VALUES (1, '研发', 'synthetic-private'), (2, NULL, NULL);
CREATE TABLE g2.large_cell UUID 'cb200000-0000-4000-8000-000000000002' AS g2.sample ENGINE = MergeTree ORDER BY id;
INSERT INTO g2.large_cell VALUES (1, 'ok', NULL), (2, repeat('x', 1025), NULL);
CREATE TABLE g2.large_reply UUID 'cb200000-0000-4000-8000-000000000003' AS g2.sample ENGINE = MergeTree ORDER BY id;
INSERT INTO g2.large_reply SELECT number, repeat(char(1), 950), NULL FROM numbers(12);
CREATE TABLE g2.slow UUID 'cb200000-0000-4000-8000-000000000004' AS g2.sample ENGINE = MergeTree ORDER BY id;
INSERT INTO g2.slow SELECT number, 'ok', NULL FROM numbers(20);
-- Fixture-controlled delay for observing an in-flight ordinary projection; no client SQL option.
CREATE ROW POLICY g2_delay ON g2.slow FOR SELECT USING sleepEachRow(0.135) = 0 TO ALL;
CREATE TABLE g2.late UUID 'cb200000-0000-4000-8000-000000000005' AS g2.sample
ENGINE = MergeTree PARTITION BY id ORDER BY id;
INSERT INTO g2.late SELECT number, 'ok', NULL FROM numbers(16);
-- Deterministic target-side fault on one synthetic part, after ordinary parts can be streamed.
CREATE ROW POLICY g2_late_error ON g2.late FOR SELECT USING throwIf(if(id=15, sleep(0.7) + 1, 0), 'g2 fixture read error')=0 TO ALL;
CREATE TABLE g2.server_budget UUID 'cb200000-0000-4000-8000-000000000006' AS g2.sample ENGINE = MergeTree ORDER BY id;
INSERT INTO g2.server_budget SELECT 1, repeat('abcd', 524288), NULL;

CREATE TABLE g2.events UUID 'cb200000-0000-4000-8000-000000000007'
(request_id UInt64, observed_at DateTime('Asia/Tokyo'), request_date Date, private_time DateTime, preview_only Date, missing_date Date)
ENGINE = MergeTree ORDER BY observed_at;
INSERT INTO g2.events
WITH toStartOfDay(now('UTC')) AS midnight
SELECT multiIf(number=0,toUInt64(42),number=1,toUInt64(43),toUInt64('18446744073709551615')),
       midnight + toIntervalSecond([-518401,-518400,-518399,-432001,-432000,0,toInt32(toUnixTimestamp(now())-toUnixTimestamp(midnight))+600,86400][number+1]) AS instant,
       toDate(instant, 'UTC'), instant, toDate(instant, 'UTC'), toDate(instant, 'UTC') FROM numbers(8);

CREATE TABLE g2.page_events UUID 'cb200000-0000-4000-8000-000000000009'
(request_id UInt64) ENGINE = MergeTree ORDER BY request_id;
INSERT INTO g2.page_events SELECT number + 1 FROM numbers(25);

CREATE TABLE g2.plan_events UUID 'cb200000-0000-4000-8000-000000000010'
(request_date Date, id UInt32, private_label String) ENGINE = MergeTree ORDER BY request_date SETTINGS index_granularity=8;
INSERT INTO g2.plan_events SELECT toDate('2026-01-01') + toUInt16(number), number, 'fixture-private' FROM numbers(512);

CREATE TABLE g2.http_log UUID 'cb200000-0000-4000-8000-000000000008'
(request_date Date, service String, private_label String) ENGINE = MergeTree ORDER BY (request_date, service);
INSERT INTO g2.http_log VALUES ('2026-11-12','api','test'), ('2026-11-13','api','test'),
 ('2026-11-13','worker','test'), ('2026-11-19','api','test'), ('2026-11-20','worker','test');

-- v1.25.0 explorer hygiene & budget fixtures (wide >32 cols + unapproved sort col,
-- masked partition source, masked temporal column, and >32 active partitions).
CREATE TABLE g2.wide_unapproved_sort UUID 'cb200000-0000-4000-8000-000000000011'
(
  c01 UInt32, c02 UInt32, c03 UInt32, c04 UInt32, c05 UInt32, c06 UInt32,
  c07 UInt32, c08 UInt32, c09 UInt32, c10 UInt32, c11 UInt32, c12 UInt32,
  c13 UInt32, c14 UInt32, c15 UInt32, c16 UInt32, c17 UInt32, c18 UInt32,
  c19 UInt32, c20 UInt32, c21 UInt32, c22 UInt32, c23 UInt32, c24 UInt32,
  c25 UInt32, c26 UInt32, c27 UInt32, c28 UInt32, c29 UInt32, c30 UInt32,
  c31 UInt32, c32 UInt32, c33 UInt32, c34 UInt32, c35 UInt32, c36 UInt32
) ENGINE = MergeTree ORDER BY (c01, c02);
INSERT INTO g2.wide_unapproved_sort (c01, c02) VALUES (1, 10), (2, 20);

CREATE TABLE g2.masked_parts UUID 'cb200000-0000-4000-8000-000000000012'
(id UInt32, region String, event_time DateTime)
ENGINE = MergeTree PARTITION BY region ORDER BY (id, event_time);
INSERT INTO g2.masked_parts VALUES
  (1, 'secret-region-alpha', '2026-12-20 01:00:00'),
  (2, 'secret-region-beta', '2026-12-21 02:00:00');

CREATE TABLE g2.timed_masked UUID 'cb200000-0000-4000-8000-000000000013'
(event_time DateTime, secret_time DateTime)
ENGINE = MergeTree PARTITION BY toYYYYMM(event_time) ORDER BY event_time;
INSERT INTO g2.timed_masked VALUES
  ('2026-12-20 01:00:00', '2026-12-25 09:00:00'),
  ('2026-12-21 02:00:00', '2026-12-26 10:00:00');

CREATE TABLE g2.many_parts UUID 'cb200000-0000-4000-8000-000000000014'
(id UInt32)
ENGINE = MergeTree PARTITION BY id ORDER BY id;
INSERT INTO g2.many_parts SELECT number + 1 FROM numbers(40);
