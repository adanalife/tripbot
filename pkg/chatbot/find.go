package chatbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"strconv"
	"strings"
	"time"

	"github.com/adanalife/tripbot/pkg/database"
	terrors "github.com/adanalife/tripbot/pkg/errors"
	"github.com/adanalife/tripbot/pkg/helpers"
	"github.com/adanalife/tripbot/pkg/natsclient"
	"github.com/adanalife/tripbot/pkg/users"
	"gorm.io/gorm"
)

// Tunables for !find. SigLIP2 cosine similarities run low (~0–0.3), so cosine
// *distances* run high — the ceiling is calibrated against real corpus scores,
// not the intuitive "close to 0" range.
const (
	// findEmbedTimeout bounds the NATS request to the embed responder. A warm
	// responder embeds a query in about 2 s and a cold one in a little over 3;
	// the request runs inside the serial chat loop, so the bound is also how
	// long a stuck responder can stall every other command.
	findEmbedTimeout = 5 * time.Second
	// findCooldown is the shortest gap between two !find searches,
	// channel-wide. A hit also warps, but a miss doesn't, and each search
	// holds the chat loop for the couple of seconds its embed takes.
	findCooldown = 5 * time.Second
	// findCandidatePool is how many nearest frames the pgvector search returns.
	// !find jumps to a random distinct moment among them (below the ceiling)
	// rather than always the single closest, so repeated !find <thing> tours
	// different matches. Wider than findRandomizeTopN because the nearest frames
	// cluster into a handful of moments once deduped.
	findCandidatePool = 40
	// findMomentBucketSec groups frames from the same clip within this many
	// seconds into one "moment", so near-identical adjacent frames don't crowd
	// the randomization down to a single spot on stream.
	findMomentBucketSec = 60.0
	// findRandomizeTopN caps how many distinct moments the pick randomizes over,
	// keeping the jump reasonably close while still varied.
	findRandomizeTopN = 10
	// findMaxDistance is the cosine-distance ceiling for "close enough to jump".
	// pgvector's <=> is (1 - cosine_similarity). Above this we treat the query
	// as a miss rather than yanking the stream to a bad match. The gap is narrow
	// and the ceiling sits in the middle of it: on video-pipeline's find-eval set
	// against the stage corpus (327k SigLIP2 frames), real queries' best hit
	// ranges 0.818-0.919 (0.929 for a facet-filtered one like "sunset in nevada",
	// whose candidate pool is smaller) while nonsense queries bottom out at 0.941
	// ("a close-up portrait of a smiling face"); the easy nonsense sits near
	// 0.98. Loosening past 0.94 admits garbage, tightening under 0.92 drops real
	// matches, and the scale is a property of the checkpoint: re-run find-eval
	// before changing either the model or this number.
	findMaxDistance = 0.93
	// findJumpLeadInSec lands the playhead this many seconds BEFORE the matched
	// frame, so the moment is still upcoming when playback resumes (we don't
	// want to land right on it and have it slip past on stream) and so it plays
	// out in view after the warp overlay clears rather than being hidden by it.
	// The playout client clamps a resulting negative timestamp to start-of-clip.
	findJumpLeadInSec = 12.0
	// similarMaxDistance caps how far a frame may sit from the one on screen to
	// count as a look-alike for !similar. Image-to-image distances run far lower
	// than the text-to-image ones findMaxDistance guards: on the stage corpus a
	// frame's nearest neighbour from another day lands at 0.04-0.10, against
	// 0.03-0.04 for the adjacent frame of its own clip, so 0.15 only trips when
	// the corpus holds nothing of the kind (a sparse embed pass, a one-off scene).
	similarMaxDistance = 0.15
)

// findEmbedRequest / findEmbedResponse are the NATS request/reply wire format
// on tripbot.<env>.find.embed. The video-pipeline embed responder (cv-responder;
// one replica in prod, scaled to zero on stage) parses the natural-language
// query, embeds the visual residual with SigLIP2, and replies with the query
// vector plus the structured place/time facets it stripped out; tripbot applies
// those as SQL filters against
// frame_embeddings here in Go. Duplicated by hand in the two repos — keep in
// sync (same convention as the eventbus envelopes across tripbot/console).
type findEmbedRequest struct {
	Query string `json:"query"`
}

type findEmbedResponse struct {
	// Vector is the query embedding, same dimensionality + model as the rows in
	// frame_embeddings (SigLIP2 so400m NaFlex, 1152-dim).
	Vector []float32 `json:"vector"`
	// Model is the checkpoint the responder embedded with; the search filters
	// frame_embeddings.model to it so vectors from different checkpoints are
	// never compared in one ranking.
	Model string `json:"model"`
	// States / Months are the structured facets parsed out of the query
	// ("...in nevada", "...in May") — applied as filters on the videos join.
	States []string `json:"states,omitempty"`
	Months []int    `json:"months,omitempty"`
	// Error, when non-empty, is a responder-side failure (e.g. model not loaded).
	Error string `json:"error,omitempty"`
}

// findEmbedSubject is the request/reply subject the embed responder serves.
func findEmbedSubject(env string) string {
	return fmt.Sprintf("tripbot.%s.find.embed", env)
}

// SearchHit is one ranked frame from the visual search: which clip, how far in,
// the state it was filmed in, and the cosine distance (smaller = closer match).
type SearchHit struct {
	Slug     string
	TsSec    float64
	State    string
	Distance float64
}

// Search runs visual search over the dashcam corpus for !find. Tests inject a
// fake; production uses realSearch, which requests a query embedding from the
// video-pipeline responder over NATS and runs the pgvector cosine search.
type Search interface {
	// Find returns the closest frames to query (nearest first) among the
	// clips in the live corpora, or an empty slice when nothing matches / the
	// corpora aren't embedded. A non-nil error means the search itself
	// couldn't run (responder down, NATS off, DB error).
	Find(ctx context.Context, query string) ([]SearchHit, error)
	// Similar returns the frames closest to the one tsSec into slug, nearest
	// first, among clips in the live corpora filmed on a different day than
	// slug: the "seen this before?" lookup behind !similar. An empty slice
	// when slug has no embedded frame; errors as Find.
	Similar(ctx context.Context, slug string, tsSec float64) ([]SearchHit, error)
}

// errSearchUnavailable is returned when NATS isn't connected, so the embed
// request can't be made. Surfaces to chat as "Search isn't available right
// now" — also what an env with no responder replica gets.
var errSearchUnavailable = errors.New("search unavailable: NATS not connected")

// realSearch is the production Search adapter. Beyond the env its NATS
// subjects are namespaced by and the live corpora it searches, it holds no
// state: the embed request goes through the pkg/natsclient singleton and the
// pgvector query through the process-wide DB (like realSessions).
type realSearch struct {
	env     string
	corpora []string
}

func (s realSearch) Find(ctx context.Context, query string) ([]SearchHit, error) {
	resp, err := requestEmbedding(ctx, s.env, query)
	if err != nil {
		return nil, err
	}
	return searchFrameEmbeddings(ctx, database.GormDB(), resp.Vector, resp.Model, s.corpora, resp.States, resp.Months, findCandidatePool)
}

func (s realSearch) Similar(ctx context.Context, slug string, tsSec float64) ([]SearchHit, error) {
	return similarFrameEmbeddings(ctx, database.GormDB(), slug, tsSec, s.corpora, findCandidatePool)
}

// requestEmbedding asks the video-pipeline responder to embed query, returning
// the vector + parsed facets. The model lives there (it's heavy + Python), so
// this is a NATS request/reply hop rather than an in-process embed.
func requestEmbedding(_ context.Context, env, query string) (findEmbedResponse, error) {
	conn := natsclient.Conn()
	if conn == nil {
		return findEmbedResponse{}, errSearchUnavailable
	}
	payload, err := json.Marshal(findEmbedRequest{Query: query})
	if err != nil {
		return findEmbedResponse{}, err
	}
	msg, err := conn.Request(findEmbedSubject(env), payload, findEmbedTimeout)
	if err != nil {
		return findEmbedResponse{}, fmt.Errorf("embed responder request: %w", err)
	}
	var resp findEmbedResponse
	if err := json.Unmarshal(msg.Data, &resp); err != nil {
		return findEmbedResponse{}, fmt.Errorf("decode embed response: %w", err)
	}
	if resp.Error != "" {
		return findEmbedResponse{}, fmt.Errorf("embed responder: %s", resp.Error)
	}
	if len(resp.Vector) == 0 {
		return findEmbedResponse{}, errors.New("embed responder returned an empty vector")
	}
	return resp, nil
}

// searchFrameEmbeddings runs the pgvector cosine search: the nearest frames to
// vec, filtered to the responder's model, the live corpora's clips, and any
// parsed state/month facets.
// Ports video-pipeline's search.py SQL to Go (tripbot owns the DB). Exported-ish
// as a standalone func so it's sqlmock-testable without NATS or a real model.
func searchFrameEmbeddings(ctx context.Context, db *gorm.DB, vec []float32, model string, corpora []string, states []string, months []int, limit int) ([]SearchHit, error) {
	if len(vec) == 0 {
		return nil, errors.New("empty query vector")
	}
	lit := vectorLiteral(vec)

	// Explicit SQL (not the builder) so the two ?::vector binds — distance in
	// SELECT, ordering in ORDER BY — land in a predictable placeholder order,
	// and ORDER BY references the expression directly so the HNSW index applies.
	sql := `SELECT v.slug AS slug, fe.ts_sec AS ts_sec, v.state AS state,
       fe.embedding <=> ?::vector AS distance
FROM frame_embeddings fe
JOIN videos v ON v.id = fe.video_id
WHERE fe.model = ?
  AND v.corpus IN ?`
	args := []any{lit, model, corpora}

	if len(states) > 0 {
		lower := make([]string, len(states))
		for i, s := range states {
			lower[i] = strings.ToLower(s)
		}
		sql += "\n  AND lower(v.state) IN ?"
		args = append(args, lower)
	}
	if len(months) > 0 {
		sql += "\n  AND extract(month FROM v.date_filmed)::int IN ?"
		args = append(args, months)
	}
	sql += "\nORDER BY fe.embedding <=> ?::vector\nLIMIT ?"
	args = append(args, lit, limit)

	var hits []SearchHit
	if err := db.WithContext(ctx).Raw(sql, args...).Scan(&hits).Error; err != nil {
		return nil, err
	}
	return hits, nil
}

// vectorLiteral renders a float slice as pgvector's text input form,
// "[0.1,0.2,...]". 32-bit precision matches the stored vector(1152) column.
func vectorLiteral(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'f', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// findRandIntn is the randomness seam for moment selection; tests override it
// to force a deterministic pick.
var findRandIntn = rand.Intn

// pickFindHit chooses which matching frame to jump to. Rather than always the
// single closest frame (which makes !find deterministic — !find bridge would
// land the same bridge every time), it collapses the nearest frames into
// distinct moments — adjacent frames of one clip embed near-identically — and
// picks one at random from the closest few, so repeated !find <thing> tours
// different matches with no stored state. hits must be ordered nearest-first;
// the caller guarantees hits[0] is under findMaxDistance, so at least one
// moment always qualifies.
func pickFindHit(hits []SearchHit) SearchHit {
	seen := make(map[string]bool)
	moments := make([]SearchHit, 0, findRandomizeTopN)
	for _, h := range hits {
		if h.Distance > findMaxDistance {
			continue
		}
		key := fmt.Sprintf("%s:%d", h.Slug, int(h.TsSec/findMomentBucketSec))
		if seen[key] {
			continue
		}
		seen[key] = true
		moments = append(moments, h)
		if len(moments) == findRandomizeTopN {
			break
		}
	}
	if len(moments) == 0 {
		return hits[0]
	}
	return moments[findRandIntn(len(moments))]
}

// findAllowed reports whether a !find search may run at now, channel-wide,
// and if so records it.
func (a *App) findAllowed(now time.Time) bool {
	a.lastFindMu.Lock()
	defer a.lastFindMu.Unlock()
	if !a.lastFind.IsZero() && now.Sub(a.lastFind) < findCooldown {
		return false
	}
	a.lastFind = now
	return true
}

// findCmd implements !find: visual search over the dashcam corpus, jumping the
// stream to the closest matching moment. Shares the playback-jump rate-limiter
// with !timewarp / !jump so the playhead can't be yanked too often.
func (a *App) findCmd(ctx context.Context, user *users.User, params []string) {
	slog.InfoContext(ctx, "ran !find", "username", user.Username)

	if !user.Broadcaster && a.emergency(ctx, findOffFlagKey) {
		a.Reply(ctx, "Find is switched off right now, sorry!")
		return
	}

	// Playout playback isn't wired up on the dev Mac (same guard as !jump).
	if runningOnDarwin() {
		a.Reply(ctx, "Sorry, find isn't available right now")
		return
	}

	// rate-limit non-admins, shared with the other playback jumps.
	if a.warpCoolingDown(ctx, user) {
		return
	}

	if len(params) == 0 {
		a.Reply(ctx, "Usage: !find <something you want to see, e.g. a tunnel at sunset>")
		return
	}
	query := strings.Join(params, " ")

	// "!find utah" (usually typed as its !goto alias) means the state, not a
	// scene that looks like one. Full names only: two-letter codes collide with
	// real words ("ok", "hi", "or").
	if helpers.StateToStateAbbrev(query) != "" {
		a.jumpCmd(ctx, user, params)
		return
	}

	// Every search, hit or miss, spends the channel's find budget.
	if !user.Broadcaster && !a.findAllowed(time.Now()) {
		a.Reply(ctx, "One search at a time! Try again in a few seconds.")
		return
	}

	// Acknowledge immediately — the embed + pgvector search can take several
	// seconds, and without a reply the command looks dead. Remove once the
	// search is consistently fast.
	a.Reply(ctx, fmt.Sprintf("@%s 👀", user.Username))

	// The search runs off the chat loop, which handles one message at a time:
	// held here, every message behind this one would wait out the embed.
	a.finds.Go(func() { a.searchAndJump(ctx, user.Username, query) })
}

// searchAndJump is the slow half of !find: the search, then the verdict in
// chat and the jump.
func (a *App) searchAndJump(ctx context.Context, username, query string) {
	hit, err := a.findHit(ctx, query)
	if errors.Is(err, errFindMiss) {
		a.Reply(ctx, "Couldn't find anything like that 😔")
		return
	}
	if err != nil {
		a.Reply(ctx, "Search isn't available right now, sorry!")
		return
	}

	// Don't name the state — a viewer can still guess where this is. Nor the
	// query: a reply carrying viewer text lets anyone put words in the bot's
	// mouth, on the broadcast itself on TikTok and Instagram.
	a.Reply(ctx, "Found it! Jumping there...")

	if err := a.jumpToHit(ctx, username, hit); err != nil {
		a.Reply(ctx, "Found it, but couldn't jump there — sorry!")
	}
}

// errFindMiss means the search ran but nothing was close enough to jump to.
var errFindMiss = errors.New("no close enough match")

// findHit runs the visual search and picks the moment to jump to. It returns
// errFindMiss when the search ran and nothing cleared findMaxDistance; any
// other error means the search itself couldn't run.
func (a *App) findHit(ctx context.Context, query string) (SearchHit, error) {
	// The search stays in the live corpora: a parked clip's frames are
	// embedded too, and playout refuses a jump into one.
	hits, err := a.Search.Find(ctx, query)
	if err != nil {
		slog.ErrorContext(ctx, "find search failed", "err", err, "query", query)
		return SearchHit{}, err
	}
	if len(hits) == 0 || hits[0].Distance > findMaxDistance {
		return SearchHit{}, errFindMiss
	}
	return pickFindHit(hits), nil
}

// jumpToHit covers the jump with the full-screen warp overlay (same as
// !timewarp/!guess), then lands the playhead just ahead of hit. username is
// the overlay's credit line; empty shows none.
func (a *App) jumpToHit(ctx context.Context, username string, hit SearchHit) error {
	a.showTimewarpOverlay(ctx, username)
	from := a.Video.Current()

	// Land ahead of the matched frame so the moment doesn't slip past on stream.
	if err := a.Playout.PlayFileAtTimestamp(ctx, hit.Slug+".MP4", hit.TsSec-findJumpLeadInSec); err != nil {
		slog.ErrorContext(ctx, "find jump failed", "err", err, "slug", hit.Slug)
		return err
	}

	a.markTimewarp(ctx, from, a.Video.GetCurrentlyPlaying(ctx))
	setLastTimewarpTime(time.Now())
	return nil
}

// Find is !find for an operator: the same search and jump with nothing said in
// chat, answering with a verdict worth reading back instead. Unlike the chat
// command it skips the rate limit (operators are admins) and names the state,
// which only viewers playing along need kept from them. A state's full name is
// the state, as it is for the chat command.
func (a *App) Find(ctx context.Context, query string) (ok bool, detail string) {
	query = strings.TrimSpace(query)
	if query == "" {
		return false, "Find what?"
	}
	if runningOnDarwin() {
		return false, "Find isn't available on this machine."
	}
	if helpers.StateToStateAbbrev(query) != "" {
		return a.jumpToState(ctx, query)
	}
	hit, err := a.findHit(ctx, query)
	if errors.Is(err, errFindMiss) {
		return false, fmt.Sprintf("Couldn't find anything like %s.", query)
	}
	if err != nil {
		return false, "Search isn't available right now."
	}
	where := ""
	if hit.State != "" {
		where = " in " + hit.State
	}
	if err := a.jumpToHit(ctx, "", hit); err != nil {
		return false, fmt.Sprintf("Found %s%s, but couldn't jump there.", query, where)
	}
	return true, fmt.Sprintf("Found %s%s. Jumping there.", query, where)
}

// jumpToState is !jump for an operator: a random clip from the named state,
// with nothing said in chat and a verdict worth reading back.
func (a *App) jumpToState(ctx context.Context, name string) (ok bool, detail string) {
	state := helpers.NormalizeStateInput(name)
	title := helpers.TitlecaseState(state)
	vid, err := a.Video.FindRandomByState(ctx, state)
	if errors.Is(err, terrors.ErrNoFootageForState) {
		return false, fmt.Sprintf("No footage for %s yet.", title)
	}
	if err != nil {
		slog.ErrorContext(ctx, "error from finding random video for state", "err", err)
		return false, fmt.Sprintf("Couldn't look up footage for %s.", title)
	}
	if err := a.Playout.PlayFileInPlaylist(ctx, vid.File()); err != nil {
		slog.ErrorContext(ctx, "error from Playout client", "err", err)
		return false, fmt.Sprintf("Found footage for %s, but couldn't jump there.", title)
	}
	a.Video.GetCurrentlyPlaying(ctx)
	setLastTimewarpTime(time.Now())
	return true, fmt.Sprintf("Jumping to %s.", title)
}

// similarFrameEmbeddings is !similar's search: the embedded frame nearest to
// tsSec in slug is the query vector, and the ranking runs over frames of other
// clips in the live corpora filmed on a different day. Another *day* rather than another
// clip because the nearest frame in another clip is nearly always the next
// file of the same drive, which nobody would call "seen this before". Two
// statements rather than a subquery so ORDER BY sees a literal vector and the
// HNSW index applies. A slug with no embedded frame (or no date) still gets an
// answer: no anchor returns no hits, no date relaxes the filter to other clips.
func similarFrameEmbeddings(ctx context.Context, db *gorm.DB, slug string, tsSec float64, corpora []string, limit int) ([]SearchHit, error) {
	var anchor struct {
		Embedding string
		Model     string
		Day       *string
	}
	anchorSQL := `SELECT fe.embedding::text AS embedding, fe.model AS model, v.date_filmed::date::text AS day
FROM frame_embeddings fe
JOIN videos v ON v.id = fe.video_id
WHERE v.slug = ?
ORDER BY abs(fe.ts_sec - ?)
LIMIT 1`
	res := db.WithContext(ctx).Raw(anchorSQL, slug, tsSec).Scan(&anchor)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 || anchor.Embedding == "" {
		return nil, nil
	}

	sql := `SELECT v.slug AS slug, fe.ts_sec AS ts_sec, v.state AS state,
       fe.embedding <=> ?::vector AS distance
FROM frame_embeddings fe
JOIN videos v ON v.id = fe.video_id
WHERE fe.model = ?
  AND v.corpus IN ?
  AND v.slug <> ?`
	args := []any{anchor.Embedding, anchor.Model, corpora, slug}
	if anchor.Day != nil {
		sql += "\n  AND (v.date_filmed IS NULL OR v.date_filmed::date <> ?::date)"
		args = append(args, *anchor.Day)
	}
	sql += "\nORDER BY fe.embedding <=> ?::vector\nLIMIT ?"
	args = append(args, anchor.Embedding, limit)

	var hits []SearchHit
	if err := db.WithContext(ctx).Raw(sql, args...).Scan(&hits).Error; err != nil {
		return nil, err
	}
	return hits, nil
}

// similarCmd implements !similar, "seen this before?": jump to a moment from
// another day that looks like the one on screen. The query is the frame on
// screen's own embedding, so there is no responder hop; the jump path and the
// playback rate-limiter are !find's.
func (a *App) similarCmd(ctx context.Context, user *users.User, _ []string) {
	slog.InfoContext(ctx, "ran !similar", "username", user.Username)

	if runningOnDarwin() {
		a.Reply(ctx, "Sorry, similar isn't available right now")
		return
	}
	if a.warpCoolingDown(ctx, user) {
		return
	}

	vid, elapsed := a.Video.Playhead(ctx)
	if vid.Slug == "" {
		a.Reply(ctx, "Nothing's on screen to match yet")
		return
	}
	hits, err := a.Search.Similar(ctx, vid.Slug, elapsed.Seconds())
	if err != nil {
		slog.ErrorContext(ctx, "similar search failed", "err", err, "slug", vid.Slug)
		a.Reply(ctx, "Search isn't available right now, sorry!")
		return
	}
	if len(hits) == 0 || hits[0].Distance > similarMaxDistance {
		a.Reply(ctx, "Nothing else looks quite like this — first time here! 🗺️")
		return
	}

	// Don't name the state or the day — a viewer can still guess where this is.
	a.Reply(ctx, "Seen this before? 🤔 Jumping to a look-alike from another day...")

	if err := a.jumpToHit(ctx, user.Username, pickFindHit(hits)); err != nil {
		a.Reply(ctx, "Found one, but couldn't jump there — sorry!")
	}
}
