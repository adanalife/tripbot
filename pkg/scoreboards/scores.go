package scoreboards

import (
	"context"
	"log/slog"
	"slices"

	"github.com/adanalife/tripbot/pkg/database"
	"github.com/adanalife/tripbot/pkg/instrumentation"
	"github.com/lib/pq"
)

// GetScoreByName returns the score value for a given username and scoreboard
// name. One SELECT joins scores to its user and its scoreboard, both scoped to
// the platform; an unknown user, an unknown board and a user who has never
// scored on a known board all read as 0.
func GetScoreByName(ctx context.Context, platform, username, scoreboardName string) (float32, error) {
	var result struct{ Value float32 }
	err := database.GormDB().WithContext(ctx).Raw(`
		SELECT scores.value
		FROM scores
		JOIN users ON users.id = scores.user_id
		JOIN scoreboards ON scoreboards.id = scores.scoreboard_id
		WHERE users.platform = ? AND users.username = ?
		  AND scoreboards.platform = ? AND scoreboards.name = ?`,
		platform, username, platform, scoreboardName,
	).Scan(&result).Error
	if err != nil {
		slog.ErrorContext(ctx, "error getting score", "err", err)
		return -1.0, err
	}
	return result.Value, nil
}

// AddToScoreByName increases the score value for a given username and
// scoreboard name, in one statement: the CTE find-or-creates the board for this
// platform (the no-op DO UPDATE is what makes RETURNING yield the existing
// row's id), then the score row is upserted onto (user_id, scoreboard_id) so
// concurrent adds accumulate instead of racing into duplicate rows. An unknown
// username selects no row, so nothing is scored.
func AddToScoreByName(ctx context.Context, platform, username, scoreboardName string, scoreToAdd float32) error {
	err := database.GormDB().WithContext(ctx).Exec(`
		WITH scoreboard AS (
			INSERT INTO scoreboards (name, platform) VALUES (?, ?)
			ON CONFLICT (name, platform) DO UPDATE SET name = EXCLUDED.name
			RETURNING id
		)
		INSERT INTO scores (user_id, scoreboard_id, value)
		SELECT users.id, scoreboard.id, ?
		FROM users, scoreboard
		WHERE users.platform = ? AND users.username = ?
		ON CONFLICT (user_id, scoreboard_id)
		DO UPDATE SET value = scores.value + EXCLUDED.value`,
		scoreboardName, platform, scoreToAdd, platform, username,
	).Error
	if err != nil {
		slog.ErrorContext(ctx, "error adding to score", "err", err)
		return err
	}
	instrumentation.ScoreboardWrites.Inc(scoreboardName)
	return nil
}

// batchRows bounds one AddToScores statement.
const batchRows = 1000

// AddToScores is AddToScoreByName for many users at once, keyed by users.id:
// one statement per batchRows users instead of one per user. A failed batch
// leaves the batches before it applied.
func AddToScores(ctx context.Context, platform, scoreboardName string, byUserID map[int]float32) error {
	ids := make([]int64, 0, len(byUserID))
	for id := range byUserID {
		ids = append(ids, int64(id))
	}
	for chunk := range slices.Chunk(ids, batchRows) {
		values := make([]float32, len(chunk))
		for i, id := range chunk {
			values[i] = byUserID[int(id)]
		}
		err := database.GormDB().WithContext(ctx).Exec(`
			WITH scoreboard AS (
				INSERT INTO scoreboards (name, platform) VALUES (?, ?)
				ON CONFLICT (name, platform) DO UPDATE SET name = EXCLUDED.name
				RETURNING id
			)
			INSERT INTO scores (user_id, scoreboard_id, value)
			SELECT v.user_id, scoreboard.id, v.value
			FROM unnest(?::int[], ?::real[]) AS v(user_id, value), scoreboard
			ON CONFLICT (user_id, scoreboard_id)
			DO UPDATE SET value = scores.value + EXCLUDED.value`,
			scoreboardName, platform, pq.Int64Array(chunk), pq.Float32Array(values),
		).Error
		if err != nil {
			slog.ErrorContext(ctx, "error adding to scores", "err", err)
			return err
		}
		for range chunk {
			instrumentation.ScoreboardWrites.Inc(scoreboardName)
		}
	}
	return nil
}
