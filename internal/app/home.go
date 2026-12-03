package app

import (
	"math"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/EchoMusicApp/Echo-Music/internal/m3"
)

func (a *app) homePage(c *ui.Context) {
	a.continueOnDesktop(c)
	a.pageList(c)
}

func (a *app) continueOnDesktop(c *ui.Context) {
	peer, paired := a.pairedLANPeer()
	if !paired {
		return
	}
	state := a.lanRemoteStates[peer.ID]
	track := state.Current
	if state.Platform != "android" || !state.Playing || track == nil || track.VideoID == "" {
		return
	}
	freshFor := 3*lanStatePollInterval - max(c.Now().Sub(a.lanRemoteStateAt), 0)
	if freshFor <= 0 {
		return
	}
	c.After(freshFor)

	phone := state.DeviceName
	if phone == "" {
		phone = "your phone"
	}
	title := track.Title
	if title == "" {
		title = "Unknown track"
	}
	position := min(max(state.PositionMs, 0), math.MaxInt64/int64(time.Millisecond))
	if state.DurationMs > 0 {
		position = min(position, state.DurationMs)
	}
	detail := clock(time.Duration(position) * time.Millisecond)
	if track.Artist != "" {
		detail += " · " + track.Artist
	}

	sc := m3.Of(c).Scheme
	busy := a.lanHandoff.busy() || a.lanHandoffSend.busy()
	label := "Continue here"
	if busy {
		label = "Moving…"
	}
	ui.Row(c).Padding(4, pageGutter-8, 12).Shrink(0).Children(func() {
		ui.Row(c).Grow(1).MaxWidth(680).MinWidth(0).Padding(12).Gap(12).AlignItems(ui.Center).Wrap().
			Radius(m3.Large).Background(sc.SurfaceContainer).Children(func() {
			ui.Row(c).Grow(1).Basis(200).MinWidth(0).Gap(12).AlignItems(ui.Center).Children(func() {
				a.art(c, track.Thumbnail, 128, 60, m3.Medium)
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					m3.Text(c, m3.LabelMedium, "Playing on "+phone).SingleLine().TextColor(sc.Primary)
					m3.EmphasizedText(c, m3.TitleMedium, title).SingleLine().TextColor(sc.OnSurface)
					m3.Text(c, m3.BodySmall, detail).SingleLine().TextColor(sc.OnSurfaceVariant).FontFeatures("tnum")
				})
			})
			if m3.Button(c, m3.ButtonSpec{
				Label: label, Kind: m3.Tonal, Size: m3.Small40,
				Disabled: busy, Key: "continue-on-desktop",
			}).Shrink(0).Clicked() {
				a.pullHandoffFromPeer(peer)
			}
		})
	})
}
