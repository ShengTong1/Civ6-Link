package ui

import (
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"golang.org/x/sys/windows"
)

var (
	createCardRegion = windows.NewLazySystemDLL("gdi32.dll").NewProc("CreateRoundRectRgn")
	setCardRegion    = windows.NewLazySystemDLL("user32.dll").NewProc("SetWindowRgn")
	deleteCardRegion = windows.NewLazySystemDLL("gdi32.dll").NewProc("DeleteObject")
)

func roundedCard(children ...Widget) Composite {
	var card *walk.Composite
	return Composite{
		AssignTo: &card, StretchFactor: 1,
		Background: SolidColorBrush{Color: walk.RGB(255, 255, 255)},
		Layout:     VBox{Spacing: 10, Margins: Margins{Left: 16, Right: 16, Top: 18, Bottom: 18}},
		Children:   children,
		OnSizeChanged: func() {
			if card == nil {
				return
			}
			size := card.SizePixels()
			if size.Width <= 0 || size.Height <= 0 {
				return
			}
			diameter := uintptr(walk.IntFrom96DPI(18, card.DPI()))
			region, _, _ := createCardRegion.Call(0, 0, uintptr(size.Width), uintptr(size.Height), diameter, diameter)
			if region == 0 {
				return
			}
			// Windows takes ownership of the region on success.
			ok, _, _ := setCardRegion.Call(uintptr(card.Handle()), region, 1)
			if ok == 0 {
				deleteCardRegion.Call(region)
			}
		},
	}
}
