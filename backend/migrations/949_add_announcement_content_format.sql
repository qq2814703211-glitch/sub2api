ALTER TABLE announcements
    ADD COLUMN IF NOT EXISTS content_format VARCHAR(20) NOT NULL DEFAULT 'markdown'
    CONSTRAINT announcements_content_format_check CHECK (content_format IN ('markdown', 'html'));
