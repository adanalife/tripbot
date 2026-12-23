/* The bot's ignore list: viewers whose messages the bot still records but never
   acts on. Ban and timeout exist only on Twitch; this is the lever on every
   platform. One row per platform + user_key, where user_key is the platform's
   user id, or `name:<lowercased display name>` when the platform gave none.
   expires_at NULL means until lifted. */
CREATE TABLE chat_ignores (
  platform   TEXT NOT NULL,
  user_key   TEXT NOT NULL,
  username   TEXT NOT NULL DEFAULT '',
  reason     TEXT NOT NULL DEFAULT '',
  expires_at TIMESTAMP WITH TIME ZONE,
  created_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (platform, user_key)
);
