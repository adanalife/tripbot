package obs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// fakeOBSServer answers the obs-websocket handshake and any request, and
// returns the host:port to dial. dials counts accepted connections.
func fakeOBSServer(t *testing.T, dials *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"obswebsocket.json"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		dials.Add(1)
		ctx := r.Context()
		hello := map[string]any{"op": 0, "d": map[string]any{"obsWebSocketVersion": "5.5.0", "rpcVersion": 1}}
		if err := wsjson.Write(ctx, conn, hello); err != nil {
			return
		}
		for {
			var msg struct {
				Op int `json:"op"`
				D  struct {
					RequestType string `json:"requestType"`
					RequestID   string `json:"requestId"`
				} `json:"d"`
			}
			if err := wsjson.Read(ctx, conn, &msg); err != nil {
				return
			}
			var reply map[string]any
			switch msg.Op {
			case 1: // Identify
				reply = map[string]any{"op": 2, "d": map[string]any{"negotiatedRpcVersion": 1}}
			case 6: // Request
				reply = map[string]any{"op": 7, "d": map[string]any{
					"requestType":   msg.D.RequestType,
					"requestId":     msg.D.RequestID,
					"requestStatus": map[string]any{"result": true, "code": 100},
					"responseData":  json.RawMessage(`{"obsVersion":"33.0.0","obsWebSocketVersion":"5.5.0","rpcVersion":1}`),
				}}
			default:
				continue
			}
			if err := wsjson.Write(ctx, conn, reply); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func TestWebsocketAddrs(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want []string
	}{
		{"", []string{defaultOBSWebsocketAddr}},
		{"obs-youtube:4455", []string{"obs-youtube:4455"}},
		{"obs-youtube:4455,compositor-youtube:4455", []string{"obs-youtube:4455", "compositor-youtube:4455"}},
		{" obs-youtube:4455 , ,compositor-youtube:4455,", []string{"obs-youtube:4455", "compositor-youtube:4455"}},
		{" , ", []string{defaultOBSWebsocketAddr}},
	} {
		t.Setenv("OBS_WEBSOCKET_ADDR", tc.env)
		got := websocketAddrs()
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("OBS_WEBSOCKET_ADDR=%q: got %v, want %v", tc.env, got, tc.want)
		}
	}
}

func TestDialFallsBackToTheNextAddress(t *testing.T) {
	var dials atomic.Int32
	second := fakeOBSServer(t, &dials)
	// Port 1 refuses at once, as a Service with no ready pod does.
	t.Setenv("OBS_WEBSOCKET_ADDR", "127.0.0.1:1,"+second)

	client, addr, err := dial()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = client.Disconnect() }()
	if addr != second {
		t.Errorf("answered by %q, want %q", addr, second)
	}
}

func TestDialPrefersTheFirstAddress(t *testing.T) {
	var firstDials, secondDials atomic.Int32
	first := fakeOBSServer(t, &firstDials)
	second := fakeOBSServer(t, &secondDials)
	t.Setenv("OBS_WEBSOCKET_ADDR", first+","+second)

	client, err := Dial(context.Background())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = client.Disconnect() }()
	if firstDials.Load() != 1 || secondDials.Load() != 0 {
		t.Errorf("dials: first %d, second %d; want 1 and 0", firstDials.Load(), secondDials.Load())
	}
}

func TestDialNamesEveryAddressThatFailed(t *testing.T) {
	t.Setenv("OBS_WEBSOCKET_ADDR", "127.0.0.1:1,127.0.0.1:2")

	_, err := Dial(context.Background())
	if err == nil {
		t.Fatal("Dial succeeded with nothing listening")
	}
	for _, addr := range []string{"127.0.0.1:1", "127.0.0.1:2"} {
		if !strings.Contains(err.Error(), addr) {
			t.Errorf("error %q does not name %s", err, addr)
		}
	}
}
