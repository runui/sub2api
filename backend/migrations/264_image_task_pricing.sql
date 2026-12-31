-- Preserve the base price and effective multiplier across asynchronous settlement.
-- Image pricing allows free tiers. Keep the positive quote requirement for other media.
ALTER TABLE video_tasks
    ADD COLUMN quoted_base_usd numeric(24,8),
    ADD COLUMN rate_multiplier double precision NOT NULL DEFAULT 1,
    DROP CONSTRAINT video_tasks_quoted_amount_usd_check,
    ADD CONSTRAINT video_tasks_quoted_amount_usd_check CHECK (
        quoted_amount_usd < 'Infinity'::numeric AND
        (quoted_amount_usd > 0 OR (media_type = 'image' AND quoted_amount_usd = 0))
    );

-- Manually narrowed image contracts cannot be used as inferred schemas. Drop
-- their endpoint prices together with the contracts, including legacy maps
-- projected by the group editor. Keep {} distinct from NULL so deleting a
-- group's last rule cannot reactivate older video prices. Existing tasks carry
-- the result path and quote they need, and account mappings are left intact.
WITH removed AS (
    DELETE FROM fal_model_profiles WHERE profile->>'output' = 'image' RETURNING endpoint
), images AS (
    SELECT array_agg(endpoint::text) AS ids FROM removed
)
UPDATE groups AS g
SET video_model_billing_rules = CASE WHEN jsonb_typeof(g.video_model_billing_rules) = 'object'
        THEN g.video_model_billing_rules - images.ids ELSE g.video_model_billing_rules END,
    video_model_spec_prices = CASE WHEN jsonb_typeof(g.video_model_spec_prices) = 'object'
        THEN g.video_model_spec_prices - images.ids ELSE g.video_model_spec_prices END,
    video_model_prices = CASE WHEN jsonb_typeof(g.video_model_prices) = 'object'
        THEN g.video_model_prices - images.ids ELSE g.video_model_prices END,
    updated_at = NOW()
FROM images
WHERE (jsonb_typeof(g.video_model_billing_rules) = 'object' AND g.video_model_billing_rules ?| images.ids)
   OR (jsonb_typeof(g.video_model_spec_prices) = 'object' AND g.video_model_spec_prices ?| images.ids)
   OR (jsonb_typeof(g.video_model_prices) = 'object' AND g.video_model_prices ?| images.ids);
