/* Seeds the emergency switches for a chat flood, all off. On means the
   measure is in force, so an unreachable flag row reads as normal operation.
   They are permanent operator kill switches, so no removal date. One row per
   platform, per the 019 guidance. */
INSERT INTO feature_flags (key, platform, description, enabled, target_removal_date)
SELECT f.key, p.platform, f.description, FALSE, NULL
FROM (VALUES
    ('emergency.commands_mods_only', 'Emergency switch: drops every chat command from anyone but a mod or the broadcaster, with no reply and no event row. Chat lines are still recorded. Permanent kill switch.'),
    ('emergency.follower_gate', 'Emergency switch: commands marked follower-only refuse viewers who have not followed. Permanent kill switch.'),
    ('emergency.quiet_follows', 'Emergency switch: new follows are still recorded, but the bot does not thank them in chat. Permanent kill switch.')
) AS f(key, description)
CROSS JOIN (VALUES ('twitch'), ('youtube'), ('facebook'), ('instagram'), ('tiktok')) AS p(platform)
ON CONFLICT (key, platform) DO NOTHING;
