/* Seeds the emergency.find_off switch, off, beside the 074 emergency
   switches: on means !find answers "switched off" to everyone but the
   broadcaster, so no query reaches the embed responder. */
INSERT INTO feature_flags (key, platform, description, enabled, target_removal_date)
SELECT 'emergency.find_off', p.platform,
    'Emergency switch: !find answers that it is switched off for everyone but the broadcaster, so no search reaches the embed responder. Permanent kill switch.',
    FALSE, DATE '2099-12-31'
FROM (VALUES ('twitch'), ('youtube'), ('facebook'), ('instagram'), ('tiktok')) AS p(platform)
ON CONFLICT (key, platform) DO NOTHING;
