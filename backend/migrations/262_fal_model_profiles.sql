-- Contracts are shared by endpoint. Account mappings and group prices grant access separately.
CREATE TABLE IF NOT EXISTS fal_model_profiles (
    endpoint VARCHAR(255) PRIMARY KEY,
    profile JSONB NOT NULL CHECK (jsonb_typeof(profile) = 'object' AND profile->>'endpoint' = endpoint),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Keep the output type with the job so retired profiles can still be settled and served.
ALTER TABLE video_tasks ADD COLUMN IF NOT EXISTS media_type TEXT NOT NULL DEFAULT 'video'
    CHECK (media_type IN ('video', 'image', 'audio'));
