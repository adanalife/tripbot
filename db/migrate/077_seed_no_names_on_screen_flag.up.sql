/* Seeds the emergency.no_names_on_screen switch, off, beside the other
   emergency switches: on means the timewarp overlay drops its @-credit and the
   miles and guess leaderboards stay in chat, off the broadcast. */
INSERT INTO feature_flags (key, platform, description, enabled, target_removal_date)
SELECT 'emergency.no_names_on_screen', p.platform,
    'Emergency switch: viewer names stay off the overlay — no timewarp credit, no miles or guess leaderboards on screen (chat replies unchanged). Permanent kill switch.',
    FALSE, DATE '2099-12-31'
FROM (VALUES ('twitch'), ('youtube'), ('facebook'), ('instagram'), ('tiktok')) AS p(platform)
ON CONFLICT (key, platform) DO NOTHING;
