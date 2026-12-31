package chatbot

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/gateway"
	"go.opentelemetry.io/otel"
	metricsdk "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// recordingChatCounter counts Add calls.
type recordingChatCounter struct{ adds int }

func (r *recordingChatCounter) Add() { r.adds++ }

// Every inbound message lands on the counter — plain chatter and commands
// alike, since the chat-rate sample is a total, not a per-kind breakdown.
func TestHandleMessage_TalliesEveryMessage(t *testing.T) {
	app, _, _ := gatewayPlatformApp(t)
	rec := &recordingChatCounter{}
	app.ChatCounter = rec

	app.HandleMessage(context.Background(), IncomingMessage{User: "YouTubeViewer", Text: "nice stream"})
	app.HandleMessage(context.Background(), IncomingMessage{User: "YouTubeViewer", Text: "!help"})

	if rec.adds != 2 {
		t.Errorf("counter saw %d messages, want 2", rec.adds)
	}
}

// metricReader returns the one reader every metric test in this package
// collects from. The package-level instruments bind to the first provider
// installed, so a second install would read nothing.
var metricReader = sync.OnceValue(func() *metricsdk.ManualReader {
	reader := metricsdk.NewManualReader()
	otel.SetMeterProvider(metricsdk.NewMeterProvider(metricsdk.WithReader(reader)))
	return reader
})

// A message the gateway stamped with its receive time records how long it
// waited for its turn; one with no stamp (a polled platform) records nothing,
// rather than a wait measured from the zero time.
func TestInboundChat_RecordsTheWaitOfAStampedMessage(t *testing.T) {
	app, _, _ := gatewayPlatformApp(t)
	p := &gatewayChatPoller{handle: app.HandleMessage}
	beforeCount, beforeSum := chatWaitObserved(t, app.Platform)

	p.route(context.Background(), gateway.InboundChatMessage{
		Kind: gateway.KindChat, Author: "viewer", Text: "hi",
		ReceivedAt: time.Now().Add(-2 * time.Second),
	})
	p.route(context.Background(), gateway.InboundChatMessage{Kind: gateway.KindChat, Author: "viewer", Text: "hi"})

	count, sum := chatWaitObserved(t, app.Platform)
	if count-beforeCount != 1 || sum-beforeSum < 2 || sum-beforeSum > 60 {
		t.Fatalf("chat wait recorded %d observations totaling %.1fs, want one of about 2s",
			count-beforeCount, sum-beforeSum)
	}
}

// chatWaitObserved reads tripbot_chat_wait_seconds for one platform: how many
// waits were recorded and their sum in seconds. The reader is cumulative over
// the whole test binary, so callers compare a reading taken before with one
// taken after.
func chatWaitObserved(t *testing.T, platform string) (count uint64, sum float64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := metricReader().Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "tripbot_chat_wait_seconds" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Histogram[float64]).DataPoints {
				if got, _ := dp.Attributes.Value("service.platform"); got.AsString() == platform {
					count, sum = dp.Count, dp.Sum
				}
			}
		}
	}
	return count, sum
}
