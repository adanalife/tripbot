package instrumentation

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Background-audio metrics for the stream's music bed (an internet-radio
// ffmpeg_source). The 2026-06-23 outage showed the source
// can go silent in three ways with no self-heal — an EOF-wedge where OBS stops
// retrying, single-edge jitter, and a full radio outage. These series are the
// alert signal and the audit trail for the audio-fallback watchdog
// (pkg/obs/audiowatchdog), which swaps the source to a local license-clean bed
// when the radio is down (and finds OBS booted on one) and swaps back when the
// radio answers.
//
// Every series here carries the platform. The watchdog runs on every platform —
// every platform boots on the fallback and selects the radio — so one instance per platform writes each of
// these, and without the label they differ only by pod name. A rule reading
// them then has no platform to group by: max() over the lot collapses to one
// number that only goes silent when every platform does at once, which is how
// prod TikTok ran silent for eight minutes on 2026-07-29 with the metrics
// collecting and nothing firing.
var (
	obsBackgroundAudioLevelDB = mustFloat64Gauge("obs_background_audio_level_db",
		"Peak output level (dBFS, floored at -60) of the platform's background-audio source. Silence (≈ -60) for a sustained window is the 'no audio on stream' signal. Recorded only while the meter is fresh and re-exported unchanged otherwise, so read it only where obs_background_audio_level_fresh is 1.")
	obsBackgroundAudioLevelFresh = mustGauge("obs_background_audio_level_fresh",
		"1 when the platform's background-audio meter delivered a level recently enough to trust, 0 when it went stale (the OBS WebSocket subscription dropped). Recorded every watchdog tick; obs_background_audio_level_db holds its last value while this reads 0.")
	obsBackgroundAudioPlaying = mustGauge("obs_background_audio_playing",
		"1 when the platform's background-audio source's OBS media state is PLAYING, 0 when it is ended/stopped/errored/none.")
	obsBackgroundAudioOnFallback = mustGauge("obs_background_audio_on_fallback",
		"1 when the platform is on the radio bed but its background-audio source is playing a local file instead of the station — the album fallback, or the car-hum drone when the album has no tracks — 0 when the station is on air or a local bed is the selection. OBS boots on an album track, so it also reads 1 from startup until the watchdog first reaches the station.")
	radioReachable = mustGauge("radio_reachable",
		"1 when the radio stream served stream bytes on the watchdog's last probe, 0 when it timed out or returned no data. Gates the swap back from the local fallback, so it is probed only while the radio bed is stranded on the fallback; outside that it holds its last probe result. Read it only where radio_reachable_fresh is 1.")
	radioReachableFresh = mustGauge("radio_reachable_fresh",
		"1 while the audio watchdog is on the radio's fallback and probing the radio (with backoff), so radio_reachable is current; 0 when nothing probes and radio_reachable is a leftover from the last outage. Recorded every watchdog tick OBS answers, and 0 on the ticks it does not.")
	obsBackgroundAudioSwaps = mustCounter("obs_background_audio_swaps_total",
		"Total background-audio source swaps performed by the audio-fallback watchdog, labeled by direction (to_fallback|to_radio). Any to_fallback increment means the radio dropped in prod.")
	backgroundAudioBed = mustGauge("tripbot_background_audio_bed",
		"1 for the selected background-audio bed, 0 for the other, labeled by bed (radio|carhum) and platform. Exactly one bed per platform reads 1 at a time. The album is the radio's fallback rather than a selection, so it never appears here: obs_background_audio_on_fallback says when it is standing in.")
	backgroundAudioResyncs = mustCounter("tripbot_background_audio_resyncs_total",
		"Total times the audio watchdog re-read the live bed off OBS, labeled by platform. The watchdog resyncs on the first tick OBS answers after a tick it didn't, so an increment means OBS went unanswerable and came back — an OBS restart, which boots the source onto its own default bed and used to leave the store reporting the pre-restart one. Exactly one increment per process is the initial read at startup rather than a restart, so read the first as the boot and the rest as recoveries.")
	backgroundAudioAlbumTracks = mustGauge("tripbot_background_audio_album_tracks",
		"Number of tracks in the album fallback's play order, labeled by platform. 0 while the radio's fallback is on air means the album cannot play: the store rescues the stream onto the car-hum drone, and this is the only series that says the fallback album is broken.")
)

// OBSBackgroundAudio exposes the background-audio gauges + counters.
// The audio-fallback watchdog records the gauges every tick, increments the
// swap counter on each source change, and the resync counter each time it
// re-reads the live bed off OBS.
// The bed store records SetBed / SetAlbumTracks whenever the live bed changes
// or is re-read off OBS.
var OBSBackgroundAudio = obsBackgroundAudioMetrics{
	levelDB:     obsBackgroundAudioLevelDB,
	levelFresh:  obsBackgroundAudioLevelFresh,
	playing:     obsBackgroundAudioPlaying,
	onFallback:  obsBackgroundAudioOnFallback,
	reachable:   radioReachable,
	probing:     radioReachableFresh,
	swaps:       obsBackgroundAudioSwaps,
	bed:         backgroundAudioBed,
	albumTracks: backgroundAudioAlbumTracks,
	resyncs:     backgroundAudioResyncs,
}

type obsBackgroundAudioMetrics struct {
	levelDB     metric.Float64Gauge
	levelFresh  metric.Int64Gauge
	playing     metric.Int64Gauge
	onFallback  metric.Int64Gauge
	reachable   metric.Int64Gauge
	probing     metric.Int64Gauge
	swaps       metric.Int64Counter
	bed         metric.Int64Gauge
	albumTracks metric.Int64Gauge
	resyncs     metric.Int64Counter
}

// SetLevelDB records the latest peak output level (already floored at -60).
func (o obsBackgroundAudioMetrics) SetLevelDB(platform string, db float64) {
	o.levelDB.Record(context.Background(), db, platformAttr(platform))
}

// SetLevelFresh records whether the meter's level is fresh enough to trust.
func (o obsBackgroundAudioMetrics) SetLevelFresh(platform string, fresh bool) {
	o.levelFresh.Record(context.Background(), b2i(fresh), platformAttr(platform))
}

// SetPlaying records whether OBS reports the source's media state as PLAYING.
func (o obsBackgroundAudioMetrics) SetPlaying(platform string, playing bool) {
	o.playing.Record(context.Background(), b2i(playing), platformAttr(platform))
}

// SetOnFallback records whether the watchdog has the source on the local bed.
func (o obsBackgroundAudioMetrics) SetOnFallback(platform string, on bool) {
	o.onFallback.Record(context.Background(), b2i(on), platformAttr(platform))
}

// SetRadioReachable records the last radio stream probe result.
func (o obsBackgroundAudioMetrics) SetRadioReachable(platform string, reachable bool) {
	o.reachable.Record(context.Background(), b2i(reachable), platformAttr(platform))
}

// SetRadioProbing records whether the watchdog is probing the radio, i.e.
// whether the radio_reachable value is current.
func (o obsBackgroundAudioMetrics) SetRadioProbing(platform string, probing bool) {
	o.probing.Record(context.Background(), b2i(probing), platformAttr(platform))
}

// SetBed records whether a bed is the one on air for a platform. The caller
// writes every bed it knows about on each change — the live one and the rest —
// rather than only the winner, so no series is left reading 1 for a bed that
// stopped playing. Bed switches are rare, so the extra writes are free.
func (o obsBackgroundAudioMetrics) SetBed(platform, bed string, live bool) {
	o.bed.Record(context.Background(), b2i(live),
		metric.WithAttributes(attribute.String("bed", bed)), platformAttr(platform))
}

// SetAlbumTracks records how many tracks the album fallback's play order holds.
// 0 is the interesting value: the fallback has nothing to advance to.
func (o obsBackgroundAudioMetrics) SetAlbumTracks(platform string, n int) {
	o.albumTracks.Record(context.Background(), int64(n), platformAttr(platform))
}

// IncSwap counts a source swap; direction is "to_fallback" or "to_radio".
func (o obsBackgroundAudioMetrics) IncSwap(platform, direction string) {
	o.swaps.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("direction", direction)), platformAttr(platform))
}

// IncResync counts one re-read of the live bed off OBS.
func (o obsBackgroundAudioMetrics) IncResync(platform string) {
	o.resyncs.Add(context.Background(), 1, platformAttr(platform))
}
