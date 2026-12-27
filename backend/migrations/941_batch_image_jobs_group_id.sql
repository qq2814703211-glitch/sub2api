ALTER TABLE batch_image_jobs
    ADD COLUMN IF NOT EXISTS group_id BIGINT NULL;
