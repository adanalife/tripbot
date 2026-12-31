package obs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/adanalife/tripbot/pkg/contract"
	goobs "github.com/andreykaipov/goobs"
)

// defaultOBSWebsocketAddr is the fallback dialed when OBS_WEBSOCKET_ADDR is
// unset. Derived from the shared contract so it tracks the canonical
// obs-twitch service name + websocket port instead of drifting when OBS is
// renamed (it was left as the pre-per-platform "obs:4455" once and broke the
// watchdog on stage). In-cluster, cdk8s stamps OBS_WEBSOCKET_ADDR per platform
// so the YouTube stack dials obs-youtube; this default only covers the
// env-unset case.
var defaultOBSWebsocketAddr = fmt.Sprintf("%s:%d", contract.ServiceOBSTwitch, contract.PortOBSWebsocket)

// Dial opens an OBS WebSocket connection using the same env vars
// PollStreamingActive reads (OBS_WEBSOCKET_ADDR / OBS_WEBSOCKET_PASSWD),
// applying any extra goobs options on top of the password. Callers are
// responsible for client.Disconnect(). Returns an error if either OBS is
// unreachable or the password is rejected; caller logs at the appropriate
// level for its context.
//
// OBS_WEBSOCKET_ADDR may list several addresses separated by commas. They are
// tried in order and the first that answers wins, so a platform whose program
// comes from either OBS or a compositor (only one of the two runs at a time)
// lists both and the client follows whichever is up. The error returned when
// none answers joins every attempt's error.
//
// Exported so the audio-fallback watchdog's long-lived volume-meter
// connection can add goobs.WithEventSubscriptions without duplicating the
// addr/password resolution.
func Dial(_ context.Context, opts ...goobs.Option) (*goobs.Client, error) {
	client, _, err := dial(opts...)
	return client, err
}

// dial is Dial that also reports which address answered.
func dial(opts ...goobs.Option) (*goobs.Client, string, error) {
	passwd := os.Getenv("OBS_WEBSOCKET_PASSWD")
	if passwd == "" {
		passwd = "adanalife"
	}
	var errs []error
	for _, addr := range websocketAddrs() {
		client, err := goobs.New(addr, append([]goobs.Option{goobs.WithPassword(passwd)}, opts...)...)
		if err == nil {
			return client, addr, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", addr, err))
	}
	return nil, "", errors.Join(errs...)
}

// websocketAddrs is the ordered list of OBS WebSocket addresses Dial tries.
func websocketAddrs() []string {
	var addrs []string
	for _, addr := range strings.Split(os.Getenv("OBS_WEBSOCKET_ADDR"), ",") {
		if addr = strings.TrimSpace(addr); addr != "" {
			addrs = append(addrs, addr)
		}
	}
	if len(addrs) == 0 {
		return []string{defaultOBSWebsocketAddr}
	}
	return addrs
}

// StartStreamOn tells OBS to begin streaming over an existing connection.
func StartStreamOn(client *goobs.Client) error {
	_, err := client.Stream.StartStream()
	return err
}

// StopStreamOn tells OBS to stop streaming over an existing connection.
// obs-websocket answers as soon as the stop is initiated; StreamActiveOn is
// how a caller waits for the output to actually go down.
func StopStreamOn(client *goobs.Client) error {
	_, err := client.Stream.StopStream()
	return err
}

// StreamActiveOn reads OBS's raw outputActive flag over an existing
// connection. Note a reconnecting output still reports active.
func StreamActiveOn(client *goobs.Client) (bool, error) {
	resp, err := client.Stream.GetStreamStatus()
	if err != nil {
		return false, err
	}
	return resp.OutputActive, nil
}

// StartStream tells OBS to begin streaming. Opens a fresh connection per
// call — toggle clicks are rare, so a long-lived shared client isn't worth
// the coordination cost. A caller issuing several requests in a row holds one
// connection and uses the *On helpers instead.
func StartStream(ctx context.Context) error {
	client, err := Dial(ctx)
	if err != nil {
		return err
	}
	defer disconnect(ctx, client)
	return StartStreamOn(client)
}

// StopStream tells OBS to stop streaming. Symmetric to StartStream.
func StopStream(ctx context.Context) error {
	client, err := Dial(ctx)
	if err != nil {
		return err
	}
	defer disconnect(ctx, client)
	return StopStreamOn(client)
}

// disconnect closes a client and logs a failure to close — never fatal, the
// request it was opened for has already been answered.
func disconnect(ctx context.Context, client *goobs.Client) {
	if err := client.Disconnect(); err != nil {
		slog.WarnContext(ctx, "obs disconnect", "err", err)
	}
}

// ErrUnreachable is returned by GetStreamStatus when OBS itself can't be
// reached — distinguishes "OBS is down" from "OBS replied 'not streaming'".
// Callers can render a different UX for the unreachable case.
var ErrUnreachable = errors.New("obs websocket unreachable")

// GetStreamStatus reports whether OBS is currently streaming. Returns
// ErrUnreachable wrapped with the underlying dial error when OBS itself
// can't be reached, so the admin panel can render "OBS unreachable"
// rather than a misleading "not streaming."
func GetStreamStatus(ctx context.Context) (bool, error) {
	client, err := Dial(ctx)
	if err != nil {
		return false, errors.Join(ErrUnreachable, err)
	}
	defer disconnect(ctx, client)
	return StreamActiveOn(client)
}

// StreamState is OBS's streaming output as three distinct states rather than a
// boolean. Reconnecting is deliberately not folded into either neighbor: it is
// neither healthy nor idle, and a caller that collapses it into "not streaming"
// stands down on the one state where OBS has already admitted something is
// wrong.
type StreamState int

const (
	// StreamInactive: the output is stopped. Nothing is wrong and nothing is
	// streaming — a parked or scaled-down instance lives here.
	StreamInactive StreamState = iota
	// StreamReconnecting: OBS knows the RTMP session failed and is retrying.
	// Recovery may be underway, or OBS may have given up after one attempt;
	// only elapsed time tells those apart from outside.
	StreamReconnecting
	// StreamSteady: outputActive with no reconnect in progress. The silent
	// half-open lives here — OBS believes it is streaming, which is why this
	// state still has to be cross-checked against the platform.
	StreamSteady
)

func (s StreamState) String() string {
	switch s {
	case StreamReconnecting:
		return "reconnecting"
	case StreamSteady:
		return "steady"
	default:
		return "inactive"
	}
}
