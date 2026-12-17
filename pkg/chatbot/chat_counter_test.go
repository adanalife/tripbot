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
	reader := metricReader()
	app, _, _ := gatewayPlatformApp(t)
	p := &gatewayChatPoller{handle: app.HandleMessage}

	p.route(context.Background(), gateway.InboundChatMessage{
		Kind: gateway.KindChat, Author: "viewer", Text: "hi",
		ReceivedAt: time.Now().Add(-2 * time.Second),
	})
	p.route(context.Background(), gateway.InboundChatMessage{Kind: gateway.KindChat, Author: "viewer", Text: "hi"})

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	var points []metricdata.HistogramDataPoint[float64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "tripbot_chat_wait_seconds" {
				points = m.Data.(metricdata.Histogram[float64]).DataPoints
			}
		}
	}
	if len(points) != 1 || points[0].Count != 1 || points[0].Sum < 2 || points[0].Sum > 60 {
		t.Fatalf("chat wait datapoints = %+v, want one observation of about 2s", points)
	}
	if platform, _ := points[0].Attributes.Value("service.platform"); platform.AsString() != app.Platform {
		t.Errorf("service.platform = %q, want %q", platform.AsString(), app.Platform)
	}
}
