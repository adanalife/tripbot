-- viewer_samples.count is the chatter total, which only an instance that
-- tracks chatters can report. Sampling the audience on the others needs a row
-- that says "nobody counted chatters" rather than "nobody was in chat": a 0
-- there would drag every chatter average toward zero.
ALTER TABLE viewer_samples ALTER COLUMN count DROP NOT NULL;
