package tui

import (
	"strings"
	"sync"

	"github.com/charmbracelet/lipgloss"
	"github.com/paulilaaso/bit/ansifonts"
)

// banner is a pre-rendered ASCII-art "afterglow" title produced by the `bit`
// ansifonts library.
type banner struct {
	lines  []string
	height int
	width  int
}

const (
	bannerFontName    = "kubasta"
	bannerSmallHeight = 28 // terminals shorter than this use the 0.5× banner
	bannerMinHeight   = 16 // below this the banner is hidden entirely
)

var (
	bannerOnce sync.Once
	banner1x   banner
	bannerHalf banner
)

// renderBanner renders "afterglow" in the kubasta font with 2-pixel character
// spacing and the pink→blue gradient. A shadow is applied only at full (1.0)
// scale. The shadow uses the minimal 1-pixel bottom-left offset so it reads as
// a bottom-left drop: the `bit` library derives shadow direction from the sign
// of the offset, and a 0 offset would sit directly behind the solid kubasta
// glyphs and be invisible.
func renderBanner(scale float64) banner {
	font, err := ansifonts.LoadFont(bannerFontName)
	if err != nil {
		return banner{
			lines:  []string{lipgloss.NewStyle().Foreground(colAccent).Bold(true).Render("afterglow")},
			height: 1,
			width:  9,
		}
	}
	opts := ansifonts.RenderOptions{
		CharSpacing:   charSpacingFor(scale),
		TextColor:     "#ff8cf0",
		GradientColor: "#8db5ff",
		UseGradient:   true,
		ScaleFactor:   scale,
	}
	if scale >= 1.0 {
		opts.ShadowEnabled = true
		opts.ShadowHorizontalOffset = -1 // left
		opts.ShadowVerticalOffset = 0    // none
		opts.ShadowStyle = ansifonts.DarkShade
	}
	lines := ansifonts.RenderTextWithOptions("afterglow", font, opts)
	if len(lines) == 0 {
		return banner{lines: []string{"afterglow"}, height: 1, width: 9}
	}
	w := 0
	for _, l := range lines {
		if vw := lipgloss.Width(l); vw > w {
			w = vw
		}
	}
	return banner{lines: lines, height: len(lines), width: w}
}

// charSpacingFor returns the character spacing for the given scale: 2 at full
// scale, 1 at the half scale where tighter spacing reads better.
func charSpacingFor(scale float64) int {
	if scale < 1.0 {
		return 1
	}
	return 2
}

// bannerFor picks the banner scale for the current terminal size and app state.
// Scale is 1.0 on tall terminals, 0.5 on short ones — and a conversation being
// open also forces the compact 0.5× banner so the conversation pane keeps as
// much room as possible. If the chosen banner does not fit the width the other
// scale is tried, and if neither fits the banner is hidden.
func bannerFor(height, width int, detailOpen bool) (banner, bool) {
	bannerOnce.Do(func() {
		banner1x = renderBanner(1.0)
		bannerHalf = renderBanner(0.5)
	})
	if height < bannerMinHeight {
		return banner{}, false
	}
	compact := height < bannerSmallHeight || detailOpen
	prefer := banner1x
	if compact {
		prefer = bannerHalf
	}
	if fits(prefer, width) {
		return prefer, true
	}
	alt := bannerHalf
	if compact {
		alt = banner1x
	}
	if fits(alt, width) {
		return alt, true
	}
	return banner{}, false
}

func fits(b banner, width int) bool {
	return width >= b.width+2
}

// BannerText is the banner for output outside the TUI, such as --version: the
// full banner when the width has room for it, else the compact one, else the
// plain title.
func BannerText(width int) string {
	if b, ok := bannerFor(bannerSmallHeight, width, false); ok {
		return strings.Join(b.lines, "\n")
	}
	return styleAppTitle.Render("afterglow")
}
