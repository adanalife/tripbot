package chatbot

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/adanalife/tripbot/pkg/natsclient"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// connectEmbedNATS starts an in-process nats-server, installs a client
// connection as the natsclient singleton, and returns it so a test can stand
// in for the embed responder.
func connectEmbedNATS(t *testing.T) *nats.Conn {
	t.Helper()
	ns, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatalf("new nats server: %v", err)
	}
	go ns.Start()
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("embedded nats server not ready")
	}
	t.Cleanup(ns.Shutdown)

	nc, err := nats.Connect(ns.ClientURL())
	if err != nil {
		t.Fatalf("connect to embedded server: %v", err)
	}
	t.Cleanup(nc.Close)
	natsclient.SetConn(nc)
	t.Cleanup(func() { natsclient.SetConn(nil) })
	return nc
}

// respondEmbed answers every request on the testing env's embed subject with
// reply, and returns a channel carrying each request payload it saw.
func respondEmbed(t *testing.T, nc *nats.Conn, reply string) <-chan []byte {
	t.Helper()
	seen := make(chan []byte, 1)
	if _, err := nc.Subscribe("tripbot.testing.find.embed", func(m *nats.Msg) {
		seen <- m.Data
		_ = m.Respond([]byte(reply))
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	return seen
}

func TestRequestEmbedding_ReturnsVectorAndFacets(t *testing.T) {
	nc := connectEmbedNATS(t)
	seen := respondEmbed(t, nc, `{"vector":[0.5,-0.25],"model":"siglip2","states":["Nevada"],"months":[5]}`)

	resp, err := requestEmbedding(context.Background(), "testing", "red barn in nevada in may")
	if err != nil {
		t.Fatalf("requestEmbedding: %v", err)
	}
	if len(resp.Vector) != 2 || resp.Vector[0] != 0.5 || resp.Vector[1] != -0.25 {
		t.Errorf("vector = %v, want [0.5 -0.25]", resp.Vector)
	}
	if resp.Model != "siglip2" {
		t.Errorf("model = %q, want siglip2", resp.Model)
	}
	if len(resp.States) != 1 || resp.States[0] != "Nevada" || len(resp.Months) != 1 || resp.Months[0] != 5 {
		t.Errorf("facets = %v / %v, want [Nevada] / [5]", resp.States, resp.Months)
	}

	var req map[string]string
	if err := json.Unmarshal(<-seen, &req); err != nil {
		t.Fatalf("request not valid JSON: %v", err)
	}
	if req["query"] != "red barn in nevada in may" {
		t.Errorf("request query = %q, want the viewer's query", req["query"])
	}
}

// A reply that can't be searched with must surface as an error: a zero-length
// vector reaching the pgvector query would rank nothing and read as "no match".
func TestRequestEmbedding_UnusableReplyIsAnError(t *testing.T) {
	cases := []struct {
		name    string
		reply   string
		wantErr string
	}{
		{"responder error", `{"error":"model not loaded"}`, "embed responder: model not loaded"},
		{"responder error beside a vector", `{"vector":[1],"error":"partial"}`, "embed responder: partial"},
		{"empty vector", `{"model":"siglip2"}`, "empty vector"},
		{"not JSON", `nope`, "decode embed response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nc := connectEmbedNATS(t)
			respondEmbed(t, nc, tc.reply)

			resp, err := requestEmbedding(context.Background(), "testing", "q")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
			}
			if len(resp.Vector) != 0 {
				t.Errorf("vector = %v, want none alongside an error", resp.Vector)
			}
		})
	}
}

// An env with no responder replica answers at once rather than waiting out
// the request timeout.
func TestRequestEmbedding_NoResponder(t *testing.T) {
	connectEmbedNATS(t)

	start := time.Now()
	_, err := requestEmbedding(context.Background(), "testing", "q")
	if !errors.Is(err, nats.ErrNoResponders) {
		t.Fatalf("err = %v, want nats.ErrNoResponders", err)
	}
	if elapsed := time.Since(start); elapsed > findEmbedTimeout/2 {
		t.Errorf("took %v, want an immediate no-responders answer", elapsed)
	}
}

func TestRequestEmbedding_NoNATSIsSearchUnavailable(t *testing.T) {
	natsclient.SetConn(nil)
	if _, err := requestEmbedding(context.Background(), "testing", "q"); !errors.Is(err, errSearchUnavailable) {
		t.Fatalf("err = %v, want errSearchUnavailable", err)
	}
}
