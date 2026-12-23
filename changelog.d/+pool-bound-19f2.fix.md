tripbot's Postgres pool is bounded at 20 connections per process, so a busy chat waits for a connection instead of taking the database's last ones.
