CREATE INDEX IF NOT EXISTS call_sessions_recorder_session_idx
    ON call_sessions (recorder_session_id)
    WHERE is_recorded AND status = 'active';
