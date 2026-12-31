-- Queue workers settle after the originating HTTP request has gone away.
-- Empty values keep the legacy media/video path for existing jobs.
ALTER TABLE video_tasks ADD COLUMN IF NOT EXISTS inbound_endpoint TEXT NOT NULL DEFAULT '';
