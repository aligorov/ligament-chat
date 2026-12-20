-- Keep the call media type for re-admission after a Core restart. An empty
-- actor denotes automatic recording, never a grant to the other participant.
ALTER TABLE call_sessions
    ADD COLUMN IF NOT EXISTS is_video BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS recording_actor TEXT NOT NULL DEFAULT '';
