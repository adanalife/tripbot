package onscreensServer

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	rot "github.com/adanalife/tripbot/pkg/rotator"
	"github.com/gorilla/mux"
)

// The leaderboard onscreen is registered with RenderAsHTML, so its render
// HTML must opt the JS into innerHTML (data-html="true") and ship the
// .lb-grid CSS.
func TestRenderLeaderboardEmitsHTMLMode(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/onscreens/render/leaderboard", nil)
	req = mux.SetURLVars(req, map[string]string{"name": SlugLeaderboard})
	rec := httptest.NewRecorder()

	s.onscreensRenderHandler(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-html="true"`) {
		t.Fatalf("expected data-html=\"true\" on leaderboard root, got body:\n%s", body)
	}
	if !strings.Contains(body, ".lb-grid") {
		t.Fatalf("expected .lb-grid CSS in leaderboard render, got body:\n%s", body)
	}
}

// Middle-text renders inline markdown, so its browser source must opt into
// innerHTML (data-html="true") and ship the monospace `code` styling.
func TestRenderMiddleTextEmitsHTMLMode(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/onscreens/render/middle-text", nil)
	req = mux.SetURLVars(req, map[string]string{"name": SlugMiddleText})
	rec := httptest.NewRecorder()

	s.onscreensRenderHandler(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-html="true"`) {
		t.Fatalf("expected data-html=\"true\" on middle-text root, got body:\n%s", body)
	}
	if !strings.Contains(body, ".osc code") {
		t.Fatalf("expected .osc code CSS in middle-text render, got body:\n%s", body)
	}
}

// state.json serves a Markdown-flagged onscreen as rendered HTML and a
// non-flagged one verbatim, while the stored Content stays the raw source in
// both cases. Re-setting the content re-renders, which is what keeps the memo
// behind renderedContent honest.
func TestStateHandlerRendersMarkdown(t *testing.T) {
	s := newTestServer(t)
	s.MiddleText.Show("use `!find` to search")
	// Timewarp is registered without Markdown, so its backticks stay literal.
	s.Timewarp.Show("use `!find` to search")

	// Decode the wire JSON (the encoder \u-escapes '<'/'>'; the browser's
	// JSON.parse decodes them back to real tags before innerHTML).
	state := func() map[string]struct {
		Content string `json:"content"`
	} {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/onscreens/state.json", nil)
		rec := httptest.NewRecorder()
		s.onscreensStateHandler(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("got status %d, want 200", rec.Code)
		}
		var got map[string]struct {
			Content string `json:"content"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decoding state.json: %v", err)
		}
		return got
	}

	got := state()
	if want := "use <code>!find</code> to search"; got[SlugMiddleText].Content != want {
		t.Fatalf("middle-text wire content = %q, want %q", got[SlugMiddleText].Content, want)
	}
	if want := "use `!find` to search"; got[SlugTimewarp].Content != want {
		t.Fatalf("timewarp wire content = %q, want %q (not markdown-flagged)", got[SlugTimewarp].Content, want)
	}
	// Stored Content stays untouched raw markdown.
	if c := s.MiddleText.Content(); c != "use `!find` to search" {
		t.Fatalf("stored Content was mutated: %q", c)
	}

	// A second poll over unchanged content serves the same HTML...
	if got2 := state(); got2[SlugMiddleText].Content != got[SlugMiddleText].Content {
		t.Fatalf("repeat poll content = %q, want %q", got2[SlugMiddleText].Content, got[SlugMiddleText].Content)
	}
	// ...and a re-set renders the new content.
	s.MiddleText.Show("try `!miles` instead")
	if want := "try <code>!miles</code> instead"; state()[SlugMiddleText].Content != want {
		t.Fatalf("after re-set, middle-text wire content = %q, want %q", state()[SlugMiddleText].Content, want)
	}
}

// The corner rotators take their font + shrink-to-fit budget from pkg/rotator
// rather than from the registry literal, so this asserts the rendered browser
// source actually carries those numbers. Without it a broken styleFor would ship
// a stream-visible overlay at font-size 0 with no fit width, and nothing else
// here would notice.
func TestRenderRotatorsCarryTheirBudgets(t *testing.T) {
	s := newTestServer(t)

	for _, tc := range []struct {
		slug string
		side rot.Side
	}{
		{SlugLeftMessage, rot.SideLeft},
		{SlugRightMessage, rot.SideRight},
	} {
		t.Run(tc.slug, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/onscreens/render/"+tc.slug, nil)
			req = mux.SetURLVars(req, map[string]string{"name": tc.slug})
			rec := httptest.NewRecorder()

			s.onscreensRenderHandler(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("got status %d, want 200", rec.Code)
			}
			body := rec.Body.String()
			b := rot.BudgetFor(tc.side)
			for _, want := range []string{
				fmt.Sprintf("font-size: %dpx", b.FontSizePx),
				fmt.Sprintf("width: %dpx", b.FitWidthPx),
				b.FontFamilyCSS,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("render missing %q", want)
				}
			}
			// The shrink-to-fit pass reads its limits off the box, and the
			// anchored class is what it keys off.
			for _, want := range []string{
				fmt.Sprintf(`data-max-font="%d"`, b.FontSizePx),
				fmt.Sprintf(`data-min-font="%d"`, b.MinFontSizePx),
				fmt.Sprintf(`data-fit-width="%d"`, b.FitWidthPx),
				`class="osc anchored hidden"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("render missing %s", want)
				}
			}
		})
	}
}

// The HUD page is the one browser source OBS loads, so an overlay registered
// without a place on it would never reach the stream. Each overlay gets exactly
// one box, positioned on the canvas, with the timewarp layer after them all.
func TestHUDCarriesEveryOverlay(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/onscreens/render/hud", nil)
	req = mux.SetURLVars(req, map[string]string{"name": hudPage})
	rec := httptest.NewRecorder()
	s.onscreensRenderHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	if len(hudLayout) != len(onscreenRegistry)-1 {
		t.Errorf("hudLayout has %d boxes, want one per registered overlay but timewarp (%d)", len(hudLayout), len(onscreenRegistry)-1)
	}
	warp := strings.Index(body, `<div id="warp">`)
	if warp < 0 {
		t.Fatal("hud render has no timewarp layer")
	}
	firstOverlay := strings.Index(body, `<div id="osc-`)
	for _, name := range []string{"corner-left", "corner-right"} {
		at := strings.Index(body, `<img id="`+name+`"`)
		if at < 0 || at > firstOverlay {
			t.Errorf("%s: at %d, want it on the page before the first overlay (%d), which must paint over it", name, at, firstOverlay)
		}
		req := mux.SetURLVars(httptest.NewRequest(http.MethodGet, "/onscreens/asset/"+name, nil), map[string]string{"name": name})
		rec := httptest.NewRecorder()
		s.onscreensAssetHandler(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Body.Len() == 0 {
			t.Errorf("%s: status %d, type %q, %d bytes; want a png", name, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
	}
	for slug := range onscreenRegistry {
		if slug == SlugTimewarp {
			continue
		}
		box := fmt.Sprintf(`<div id="osc-%s" `, slug)
		if n := strings.Count(body, box); n != 1 {
			t.Errorf("%s: %d boxes on the hud, want 1", slug, n)
		}
		if at := strings.Index(body, box); at > warp {
			t.Errorf("%s: box comes after the timewarp layer, which must cover it", slug)
		}
		rule := regexp.MustCompile(`#osc-` + slug + ` \{[^}]*position: absolute; left: \d+px; top: \d+px; width: [1-9]\d*px; height: [1-9]\d*px;`)
		if !rule.MatchString(body) {
			t.Errorf("%s: no canvas position in the hud stylesheet", slug)
		}
	}
}

// An unknown route 404s whatever the method, rather than answering a
// non-GET with a 200.
func TestCatchAllHandler404sEveryMethod(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut} {
		rec := httptest.NewRecorder()
		catchAllHandler(rec, httptest.NewRequest(method, "/", nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: got status %d, want 404", method, rec.Code)
		}
	}
}
