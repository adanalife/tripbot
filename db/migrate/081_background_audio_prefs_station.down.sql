UPDATE background_audio_prefs
SET album = COALESCE(album, ''), shuffle = COALESCE(shuffle, false);

ALTER TABLE background_audio_prefs
    DROP COLUMN station,
    ALTER COLUMN album SET NOT NULL,
    ALTER COLUMN shuffle SET NOT NULL;
