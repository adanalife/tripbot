Every `!find` search, hit or miss, starts a channel-wide 5 s find cooldown, and the embed request gives up after 5 s instead of 10, so a flood of misses can't stall chat commands.
