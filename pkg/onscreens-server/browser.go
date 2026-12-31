package onscreensServer

import (
	"embed"
	"encoding/json"
	"html/template"
	"log/slog"
	"net/http"
	"time"

	rot "github.com/adanalife/tripbot/pkg/rotator"
	"github.com/gorilla/mux"
)

//go:embed templates/onscreen.html.tmpl
var onscreenTemplates embed.FS

var onscreenTmpl = template.Must(template.ParseFS(onscreenTemplates, "templates/onscreen.html.tmpl"))

// gpsPNG is the GPS map overlay, embedded so the binary is self-contained and
// has no runtime dependency on the source tree — a source-relative path resolves
// to a compile-time location that doesn't exist in the slim runtime image. Kept
// in sync with the canonical assets/GPS.png at the repo root.
//
//go:embed assets/GPS.png
var gpsPNG []byte

// The grey corner boxes behind the bottom rotators, which cover the dashcam's
// burned-in GPS line and clock. Opaque crops of twitch-overlay-{left,right}.png
// in the adanalife/obs repo, whose scene draws the same boxes under this page.
var (
	//go:embed assets/corner-left.png
	cornerLeftPNG []byte
	//go:embed assets/corner-right.png
	cornerRightPNG []byte
)

// onscreenStyle controls how a single onscreen renders in its OBS browser source.
// Keep these in sync with the dimensions / fonts that the previous text_ft2_source
// and image_source entries in the OBS scene config (config/Tripbot.json.tmpl in
// the adanalife/obs repo) used.
//
// For text onscreens whose browser-source viewport overhangs a smaller on-canvas
// overlay box (the bottom-strip rotators sit on a 640px third but their grey-box
// underlay is narrower — 564px for left, 369px for right), AnchorXPx + FitWidthPx
// describe the desired "centering window" within the viewport. When both are set,
// the template switches to an anchored layout and runs a shrink-to-fit pass in JS:
// content renders at FontSizePx and shrinks down to MinFontSizePx (1px steps) until
// it fits inside FitWidthPx on a single line, then falls back to wrapping if the
// floor doesn't fit.
type onscreenStyle struct {
	Name          string       // URL slug; matches a Slug constant in this package
	IsImage       bool         // image vs. text source
	FontCSS       template.CSS // CSS font-family (only meaningful for text)
	FontSizePx    int          // default / max font-size in px (only meaningful for text)
	MinFontSizePx int          // shrink-to-fit floor (only used when FitWidthPx > 0)
	ColorCSS      template.CSS // CSS color (only meaningful for text)
	DropShadow    bool         // text-shadow on/off
	AnchorXPx     int          // center-x within the browser-source viewport (0 = use flex-center fallback)
	FitWidthPx    int          // single-line width budget for shrink-to-fit (0 = no fit pass)
	RenderAsHTML  bool         // inject content via innerHTML instead of textContent (server emits HTML for this onscreen)
	Markdown      bool         // run the onscreen's Content through renderInlineMarkdown before serving state.json (implies RenderAsHTML)
}

// ContentMarginLeftPx is the left margin (in px) that positions a
// FitWidthPx-wide, text-centered content box so its center sits at AnchorXPx
// within the browser-source viewport. It backs the anchored rotator layout's
// normal-flow centering (see templates/onscreen.html.tmpl) — the layout
// deliberately avoids position:absolute + transform, which promote the content
// to a separate compositing layer that OBS's offscreen renderer fails to
// repaint on update.
func (s onscreenStyle) ContentMarginLeftPx() int {
	return s.AnchorXPx - s.FitWidthPx/2
}

// Anchored reports whether the overlay uses the anchored shrink-to-fit layout.
func (s onscreenStyle) Anchored() bool {
	return !s.IsImage && s.FitWidthPx > 0
}

// panel is one overlay box on a rendered page. With no W it fills the
// viewport, which is how an overlay renders alone on its own page; on the HUD
// page X/Y/W/H place it on the canvas.
type panel struct {
	onscreenStyle
	X, Y, W, H int
	Mirror     bool // flip the image left-to-right
}

// onscreenPage is what the template renders: any number of overlay boxes, plus
// the full-canvas timewarp layer.
type onscreenPage struct {
	Title    string
	Corners  bool    // the grey boxes in the bottom corners, under every panel
	Panels   []panel // bottom-most first
	Timewarp bool
}

// hudPage is the render name of the page that carries every overlay at once,
// so OBS needs one full-canvas browser source instead of one per overlay.
const hudPage = "hud"

// hudLayout places each overlay on the 1920x1080 canvas, bottom-most first.
// Timewarp is absent because it covers the whole canvas, above all of these.
var hudLayout = []panel{
	{onscreenStyle: onscreenStyle{Name: SlugLeftMessage}, X: 0, Y: 1033, W: 640, H: 47},
	{onscreenStyle: onscreenStyle{Name: SlugMiddleText}, X: 640, Y: 1033, W: 640, H: 47},
	{onscreenStyle: onscreenStyle{Name: SlugRightMessage}, X: 1280, Y: 1033, W: 640, H: 47},
	// The GPS icon sits inside the right rotator's strip, facing left.
	{onscreenStyle: onscreenStyle{Name: SlugGPS}, X: 1504, Y: 1037, W: 34, H: 34, Mirror: true},
	{onscreenStyle: onscreenStyle{Name: SlugLeaderboard}, X: 1500, Y: 60, W: 400, H: 400},
	{onscreenStyle: onscreenStyle{Name: SlugWeather}, X: 24, Y: 24, W: 200, H: 64},
	{onscreenStyle: onscreenStyle{Name: SlugGasGauge}, X: 24, Y: 92, W: 560, H: 40},
	{onscreenStyle: onscreenStyle{Name: SlugMinimap}, X: 1576, Y: 843, W: 320, H: 178},
	{onscreenStyle: onscreenStyle{Name: SlugReply}, X: 24, Y: 909, W: 720, H: 112},
	// Right middle, between the leaderboard and the minimap.
	{onscreenStyle: onscreenStyle{Name: SlugStateflag}, X: 1736, Y: 600, W: 160, H: 107},
}

// pageFor returns the page a render name resolves to: the HUD, or one overlay
// alone.
func pageFor(name string) (onscreenPage, bool) {
	if name == hudPage {
		page := onscreenPage{Title: name, Corners: true, Timewarp: true}
		for _, p := range hudLayout {
			p.onscreenStyle, _ = styleFor(p.Name)
			page.Panels = append(page.Panels, p)
		}
		return page, true
	}
	style, ok := styleFor(name)
	if !ok {
		return onscreenPage{}, false
	}
	if name == SlugTimewarp {
		return onscreenPage{Title: name, Timewarp: true}, true
	}
	return onscreenPage{Title: name, Panels: []panel{{onscreenStyle: style}}}, true
}

var onscreenRegistry = map[string]onscreenStyle{
	SlugMiddleText: {
		// Content supports inline markdown (see renderInlineMarkdown) so
		// !command references render in monospace; RenderAsHTML opts the
		// browser source into innerHTML.
		Name: SlugMiddleText, FontCSS: `"Trebuchet MS", sans-serif`, FontSizePx: 18, ColorCSS: "#ffffff",
		RenderAsHTML: true, Markdown: true,
	},
	SlugLeaderboard: {
		// Server emits an HTML grid (see renderLeaderboard) so the
		// score column aligns via CSS rather than space-padding — any font
		// works.
		Name: SlugLeaderboard, FontCSS: `"Trebuchet MS", sans-serif`, FontSizePx: 18, ColorCSS: "#ffffff",
		RenderAsHTML: true,
	},
	// Both corner rotators take their font and width budget from rot.BudgetFor
	// (applied in styleFor), which the admin console also reads to warn when a
	// line won't fit — a duplicate constant here would let the warning drift off
	// the real layout. AnchorXPx stays local: it positions the box within the
	// browser-source viewport, which is layout, not a copy-length budget.
	SlugLeftMessage: {
		// Rotator lines advertise !commands, so they render markdown too.
		Name: SlugLeftMessage, ColorCSS: "#ffffff", AnchorXPx: 282,
		RenderAsHTML: true, Markdown: true,
	},
	SlugRightMessage: {
		Name: SlugRightMessage, ColorCSS: "#ffffff", AnchorXPx: 456,
		RenderAsHTML: true, Markdown: true,
	},
	SlugTimewarp: {
		Name: SlugTimewarp, FontCSS: `sans-serif`, FontSizePx: 72, ColorCSS: "#ffffff", DropShadow: true,
	},
	SlugGPS: {
		Name: SlugGPS, IsImage: true,
	},
	SlugWeather: {
		// Server emits the icon and the temperature as HTML (see weatherView).
		Name: SlugWeather, FontCSS: `"Trebuchet MS", sans-serif`, FontSizePx: 28, ColorCSS: "#ffffff", DropShadow: true,
		RenderAsHTML: true,
	},
	SlugReply: {
		// Server emits the card's HTML (see renderReply). Sized to read over
		// video rather than inside the bottom strip the other text sits in.
		Name: SlugReply, FontCSS: `"Trebuchet MS", sans-serif`, FontSizePx: 26, ColorCSS: "#ffffff",
		RenderAsHTML: true,
	},
	SlugMinimap: {
		// An image the server draws (see minimapSVG). Its content is the
		// position it was drawn for, which the page uses to reload it.
		Name: SlugMinimap, IsImage: true,
	},
	SlugStateflag: {
		// One of the embedded state flags. Its content is the state it shows,
		// which the page uses to reload it.
		Name: SlugStateflag, IsImage: true,
	},
	SlugGasGauge: {
		// Server emits the bar's HTML (see renderGasGauge).
		Name: SlugGasGauge, FontCSS: `"Trebuchet MS", sans-serif`, FontSizePx: 18, ColorCSS: "#ffffff",
		RenderAsHTML: true,
	},
}

// rotatorSides maps the two corner-rotator slugs to their Side, so styleFor can
// pull each one's font and width budget from pkg/rotator.
var rotatorSides = map[string]rot.Side{
	SlugLeftMessage:  rot.SideLeft,
	SlugRightMessage: rot.SideRight,
}

// styleFor returns the render style registered for slug. For the corner rotators
// it fills in the font and shrink-to-fit budget from pkg/rotator — the same
// values the console measures candidate copy against.
func styleFor(slug string) (onscreenStyle, bool) {
	style, ok := onscreenRegistry[slug]
	if !ok {
		return onscreenStyle{}, false
	}
	if side, isRotator := rotatorSides[slug]; isRotator {
		b := rot.BudgetFor(side)
		style.FontCSS = template.CSS(b.FontFamilyCSS)
		style.FontSizePx = b.FontSizePx
		style.MinFontSizePx = b.MinFontSizePx
		style.FitWidthPx = b.FitWidthPx
	}
	return style, true
}

// onscreensStateHandler returns a JSON snapshot of every onscreen's current
// state. The OBS browser-source HTML pages poll this endpoint and re-render.
//
// Markdown-flagged onscreens are served as HTML, rendered from their stored
// Content by renderedContent — which memoizes, so the render cost tracks content
// changes rather than the poll rate. The stored Content (and the
// JetStream-persisted middle-text state) stays the raw markdown source and only
// the served copy is HTML. The browser injects it via innerHTML because those
// onscreens are also RenderAsHTML.
func (s *Server) onscreensStateHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	snap := s.Snapshot()
	out := make(map[string]onscreenView, len(snap))
	for slug, osc := range snap {
		view := osc.view()
		if onscreenRegistry[slug].Markdown {
			view.Content = osc.renderedContent()
		}
		if slug == SlugTimewarp {
			view.NoBackground = s.timewarpNoBackground.Load()
		}
		out[slug] = view
	}
	now := time.Now()
	out[SlugWeather] = weatherView(liveLocation.snapshot(now), s.weatherOnTurn(now))
	// Last, so no overlay added to out above escapes it.
	if s.cfg.IsProduction() {
		hideUngraduated(out)
	}
	if err := json.NewEncoder(w).Encode(out); err != nil {
		slog.ErrorContext(r.Context(), "encoding onscreens state", "err", err)
	}
}

// onscreensRenderHandler returns the HTML page that an OBS browser source
// loads: one onscreen by its slug, or every onscreen at once as "hud". The
// page polls /onscreens/state.json and updates its DOM in place.
func (s *Server) onscreensRenderHandler(w http.ResponseWriter, r *http.Request) {
	name := mux.Vars(r)["name"]
	page, ok := pageFor(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := onscreenTmpl.Execute(w, page); err != nil {
		slog.ErrorContext(r.Context(), "rendering onscreen template", "err", err)
	}
}

// onscreensAssetHandler serves the raw image bytes for image-type onscreens.
// `gps` resolves to the embedded GPS overlay; `minimap` is drawn per request
// from the last position the location feed reported; `stateflag` is the flag
// of the state last shown.
func (s *Server) onscreensAssetHandler(w http.ResponseWriter, r *http.Request) {
	switch mux.Vars(r)["name"] {
	case SlugGPS:
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		if _, err := w.Write(gpsPNG); err != nil {
			slog.ErrorContext(r.Context(), "writing gps image", "err", err)
		}
	case "corner-left", "corner-right":
		png := cornerLeftPNG
		if mux.Vars(r)["name"] == "corner-right" {
			png = cornerRightPNG
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		if _, err := w.Write(png); err != nil {
			slog.ErrorContext(r.Context(), "writing corner box image", "err", err)
		}
	case SlugMinimap:
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "no-store")
		if _, err := w.Write([]byte(s.minimapSVG())); err != nil {
			slog.ErrorContext(r.Context(), "writing minimap image", "err", err)
		}
	case SlugStateflag:
		png, err := stateflagPNGs.ReadFile("assets/stateflags/" + s.Stateflag.Content() + ".png")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		if _, err := w.Write(png); err != nil {
			slog.ErrorContext(r.Context(), "writing stateflag image", "err", err)
		}
	default:
		http.NotFound(w, r)
	}
}
