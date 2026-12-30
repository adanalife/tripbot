/* Seeds the emergency.new_here switch, off, beside the other emergency
   switches: on means the overlay's left corner and a timed chat line tell
   first-time viewers what the stream is. */
INSERT INTO feature_flags (key, platform, description, enabled, target_removal_date)
SELECT 'emergency.new_here', p.platform,
    'Traffic-spike switch: the overlay''s left corner and a chat line every five minutes explain the stream to newcomers. Permanent switch.',
    FALSE, DATE '2099-12-31'
FROM (VALUES ('twitch'), ('youtube'), ('facebook'), ('instagram'), ('tiktok')) AS p(platform)
ON CONFLICT (key, platform) DO NOTHING;
