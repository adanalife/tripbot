/* Seeds the emergency switches for a chat flood, all off. On means the
   measure is in force, so an unreachable flag row reads as normal operation.
   They are permanent operator kill switches: target_removal_date is NOT NULL,
   so a far-off date stands for "no planned removal". One row per platform,
   per the 019 guidance. */
INSERT INTO feature_flags (key, platform, description, enabled, target_removal_date)
SELECT f.key, p.platform, f.description, FALSE, DATE '2099-12-31'
FROM (VALUES
    ('emergency.commands_mods_only', 'Emergency switch: drops every chat command from anyone but a mod or the broadcaster, with no reply and no event row. Chat lines are still recorded. Permanent kill switch.'),
    ('emergency.follower_gate', 'Emergency switch: commands marked follower-only refuse viewers who have not followed. Permanent kill switch.'),
    ('emergency.quiet_follows', 'Emergency switch: new follows are still recorded, but the bot does not thank them in chat. Permanent kill switch.'),
    ('emergency.user_cooldown', 'Emergency switch: each viewer but a mod or the broadcaster gets one command per 10 seconds; the rest are dropped with no reply and no event row. Permanent kill switch.'),
    ('emergency.command_budget', 'Emergency switch: caps commands from everyone but mods and the broadcaster at 30 per rolling minute on each platform; the rest are dropped with no reply and no event row. Permanent kill switch.'),
    ('emergency.no_replies', 'Emergency switch: commands from everyone but mods and the broadcaster still run and still show on screen, but the bot does not answer them in chat or on the reply overlay. Permanent kill switch.'),
    ('emergency.skip_chat_log', 'Emergency switch: ordinary chat lines are not stored or logged; the console chat pane still shows them, and lines carrying a command are still stored. Permanent kill switch.')
) AS f(key, description)
CROSS JOIN (VALUES ('twitch'), ('youtube'), ('facebook'), ('instagram'), ('tiktok')) AS p(platform)
ON CONFLICT (key, platform) DO NOTHING;
