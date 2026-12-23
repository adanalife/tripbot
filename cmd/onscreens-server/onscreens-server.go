package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/adanalife/tripbot/pkg/bootstrap"
	c "github.com/adanalife/tripbot/pkg/config/onscreens-server"
	terrors "github.com/adanalife/tripbot/pkg/errors"
	"github.com/adanalife/tripbot/pkg/natsclient"
	onscreensServer "github.com/adanalife/tripbot/pkg/onscreens-server"
	"github.com/nats-io/nats.go"
)

// version and sha are overridable at build time via
// -ldflags "-X main.version=... -X main.sha=...".
var (
	version = "dev"
	sha     = "unknown"
)

// printVersion reports the build stamp and whether --version was asked for,
// so the release gate can read the stamp off the binary itself.
func printVersion(args []string) bool {
	if len(args) < 2 || args[1] != "--version" {
		return false
	}
	fmt.Println(version, sha)
	return true
}

// httpShutdownTimeout is how long main waits for in-flight requests to
// finish before forcing connections closed. 5s matches the exporter flush
// deadlines in pkg/bootstrap — the whole shutdown path should complete in
// well under 15s so process supervisors don't SIGKILL us mid-drain.
const httpShutdownTimeout = 5 * time.Second

func main() {
	if printVersion(os.Args) {
		return
	}
	// --sample serves every overlay filled with sample content, for judging
	// them in a browser.
	sample := len(os.Args) > 1 && os.Args[1] == "--sample"
	slog.Info("onscreens-server starting", "version", version, "sample", sample)

	// Before bootstrap.Start, so there's no Sentry to report to yet — this is
	// a plain exit with the reason on stderr.
	conf, err := c.Load()
	if err != nil {
		slog.Error("could not load config", "err", err)
		os.Exit(1)
	}

	if sample {
		// No NATS, so live commands can't overwrite the sample content.
		conf.NatsURL = ""
	}

	// ctx is canceled on SIGINT/SIGTERM; srv.Start returns when that
	// happens, the drain below runs, and the process exits 0. There is no
	// separate signal-handler goroutine — this is the only shutdown path.
	ctx, flush := bootstrap.Start("onscreens-server", version, conf)
	defer flush()

	// construct the server — runs all per-onscreen init (singletons +
	// background loops) up front so the HTTP routes have everything to
	// read by the time the listener accepts.
	srv := onscreensServer.New(onscreensServer.Config{Version: version, Conf: conf})

	if sample {
		srv.ShowSample(ctx)
	}

	// Connect to NATS so Server.Start can attach subscribers. Optional —
	// when NATS_URL is empty the conn is nil and the subscriber registration
	// is skipped; HTTP remains the sole transport. The JetStream restores run
	// in the on-connect callback so they execute against a live server even
	// when the first dial loses the boot race (a node reboot brings NATS and
	// this process up together); a one-shot restore at Start would time out
	// and leave the middle text at its empty default.
	//
	// The callback also runs after every reconnect. The stream declares repeat
	// there (with a bounded retry while JetStream recovers) so a NATS restart
	// that wiped storage gets its streams back; the restore runs only once,
	// because after a reconnect the in-memory state is newer than anything a
	// persist dropped during the outage left in the stream. A reconnect
	// republishes the in-memory middle text instead, so a wiped stream holds
	// it again before the next show/hide.
	var restored sync.Once
	natsclient.Connect(conf.NatsURL, "onscreens-server", func(*nats.Conn) {
		if err := natsclient.RetryDeclare(ctx, srv.EnsureStreams); err != nil {
			slog.WarnContext(ctx, "onscreens jetstream stream setup failed; overlay state won't survive a restart", "err", err)
		}
		first := false
		restored.Do(func() { first = true; srv.RestoreFromJetStream(ctx) })
		if !first {
			srv.RepersistMiddleText(ctx)
		}
	})

	// start the webserver — blocks until ListenAndServe fails or the
	// signal context cancels
	if err := srv.Start(ctx); err != nil {
		terrors.Fatal(err, "couldn't start server")
	}

	// drain in-flight requests (so onscreens-render responses aren't cut)
	// before the deferred flush sends the exporter backlog.
	slog.Warn("shutting down")
	httpCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
	if err := srv.Shutdown(httpCtx); err != nil {
		slog.Error("error during onscreens-server HTTP shutdown", "err", err)
	}
	cancel()
}
