UPDATE viewer_samples SET count = 0 WHERE count IS NULL;
ALTER TABLE viewer_samples ALTER COLUMN count SET NOT NULL;
