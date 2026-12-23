/* The last follower list each platform's gateway returned, one row per
   platform + the platform's stable user id. No platform emits an unfollow
   event, so the follower diff compares a fresh list against these rows and
   records an `unfollow` event for every id that disappeared. seen_at is the
   last diff that still saw the follower, which bounds when they left. */
CREATE TABLE follower_snapshots (
  platform    TEXT NOT NULL,
  user_id     TEXT NOT NULL,
  login       TEXT NOT NULL DEFAULT '',
  followed_at TIMESTAMP WITH TIME ZONE,
  seen_at     TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (platform, user_id)
);
