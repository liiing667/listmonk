-- name: record-bounce
-- Insert one idempotent bounce event. Threshold actions are applied by the
-- application in a row-locked transaction so concurrent instances cannot miss
-- the threshold. Distinct reports always get distinct event keys and rows.
WITH sub AS (
    SELECT id, status FROM subscribers WHERE CASE WHEN $1 != '' THEN uuid = $1::UUID ELSE email = $2 END
),
camp AS (
    SELECT id FROM campaigns WHERE $3 != '' AND uuid = $3::UUID
)
INSERT INTO bounces (
    subscriber_id, campaign_id, type, source, meta, created_at,
    event_key, report_id, report_identity, recipient_key
)
SELECT s.id, c.id, $4::bounce_type, $5, $6::jsonb, $7,
       NULLIF($8, ''), NULLIF($9, ''), NULLIF($10, ''), NULLIF($11, '')
FROM sub s
LEFT JOIN camp c ON TRUE
ON CONFLICT (event_key) WHERE event_key IS NOT NULL AND event_key <> ''
DO UPDATE SET event_key = EXCLUDED.event_key
RETURNING subscriber_id, type;

-- name: apply-bounce-threshold
-- Apply the configured stop action after counting all persisted events for a
-- subscriber/type. The caller locks the subscriber row first; this statement
-- is kept as the canonical SQL operation for deployments that call it directly.
WITH event_count AS (
    SELECT COUNT(*) AS n
    FROM bounces
    WHERE subscriber_id = $1 AND type = $2::bounce_type
),
blocked AS (
    UPDATE subscribers SET status = 'blocklisted', updated_at = NOW()
    WHERE $3 = 'blocklist'
      AND id = $1
      AND status <> 'blocklisted'
      AND (SELECT n FROM event_count) >= $4
    RETURNING id
),
unsubscribed AS (
    UPDATE subscriber_lists sl SET status = 'unsubscribed', updated_at = NOW()
    WHERE $3 = 'unsubscribe'
      AND sl.subscriber_id = $1
      AND sl.status <> 'unsubscribed'
      AND (SELECT n FROM event_count) >= $4
),
deleted AS (
    DELETE FROM subscribers
    WHERE $3 = 'delete'
      AND id = $1
      AND (SELECT n FROM event_count) >= $4
    RETURNING id
)
SELECT (SELECT n FROM event_count) AS bounce_count,
       (SELECT id FROM blocked) AS blocked_subscriber_id,
       (SELECT id FROM deleted) AS deleted_subscriber_id;

-- name: query-bounces
SELECT COUNT(*) OVER () AS total,
    bounces.id,
    bounces.type,
    bounces.source,
    bounces.meta,
    bounces.created_at,
    bounces.subscriber_id,
    subscribers.uuid AS subscriber_uuid,
    subscribers.email AS email,
    subscribers.name AS subscriber_name,
    subscribers.status as subscriber_status,
    (
        CASE WHEN bounces.campaign_id IS NOT NULL
        THEN JSON_BUILD_OBJECT('id', bounces.campaign_id, 'name', campaigns.name)
        ELSE NULL END
    ) AS campaign
FROM bounces
LEFT JOIN subscribers ON (subscribers.id = bounces.subscriber_id)
LEFT JOIN campaigns ON (campaigns.id = bounces.campaign_id)
WHERE ($1 = 0 OR bounces.id = $1)
    AND ($2 = 0 OR bounces.campaign_id = $2)
    AND ($3 = 0 OR bounces.subscriber_id = $3)
    AND ($4 = '' OR bounces.source = $4)
    AND ($5 = '' OR bounces.type = $5::bounce_type)
    AND ($8 OR EXISTS (
        SELECT 1 FROM subscriber_lists
        WHERE subscriber_id = bounces.subscriber_id AND list_id = ANY($9::INT[])
    ))
ORDER BY %order% OFFSET $6 LIMIT (CASE WHEN $7 < 1 THEN NULL ELSE $7 END);

-- name: delete-bounces
DELETE FROM bounces WHERE (CASE WHEN $2 THEN
    ($3 = 0 OR campaign_id = $3)
    AND ($4 = '' OR source = $4)
    AND ($5 = '' OR type = $5::bounce_type)
ELSE id = ANY($1) END)
    AND ($6 OR EXISTS (
        SELECT 1 FROM subscriber_lists
        WHERE subscriber_id = bounces.subscriber_id AND list_id = ANY($7::INT[])
    ));

-- name: delete-bounces-by-subscriber
WITH sub AS (
    SELECT id FROM subscribers WHERE CASE WHEN $1 > 0 THEN id = $1 ELSE uuid = $2 END
)
DELETE FROM bounces WHERE subscriber_id = (SELECT id FROM sub);

-- name: blocklist-bounced-subscribers
WITH subs AS (
    SELECT subscriber_id FROM bounces
    WHERE (CASE WHEN CARDINALITY($1::INT[]) > 0 THEN id = ANY($1)
    ELSE ($2 = 0 OR campaign_id = $2)
        AND ($3 = '' OR source = $3)
        AND ($4 = '' OR type = $4::bounce_type)
    END)
    AND ($5 OR (EXISTS (
        SELECT 1 FROM subscriber_lists
        WHERE subscriber_id = bounces.subscriber_id AND list_id = ANY($6::INT[])
    ) AND NOT EXISTS (
        SELECT 1 FROM subscriber_lists
        WHERE subscriber_id = bounces.subscriber_id AND NOT (list_id = ANY($6::INT[]))
    )))
),
b AS (
    UPDATE subscribers SET status='blocklisted', updated_at=NOW()
    WHERE id = ANY(SELECT subscriber_id FROM subs)
)
UPDATE subscriber_lists SET status='unsubscribed', updated_at=NOW()
    WHERE subscriber_id = ANY(SELECT subscriber_id FROM subs);

