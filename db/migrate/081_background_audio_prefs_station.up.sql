-- The radio station each platform is tuned to, so a restart returns to it. OBS
-- boots on a local file, which names no station. The album columns belong to a
-- selection the bot doesn't offer, so a row can leave them empty.
ALTER TABLE background_audio_prefs
    ADD COLUMN station TEXT NOT NULL DEFAULT '',
    ALTER COLUMN album DROP NOT NULL,
    ALTER COLUMN shuffle DROP NOT NULL;
