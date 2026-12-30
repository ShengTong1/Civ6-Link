package ui

import (
	"sync"
	"syscall"
	"unsafe"

	"github.com/lxn/walk"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

// GDI calls that the win package does not wrap.
var (
	user32DLL       = windows.NewLazySystemDLL("user32.dll")
	gdi32DLL        = windows.NewLazySystemDLL("gdi32.dll")
	user32FillRect  = user32DLL.NewProc("FillRect")
	gdi32SolidBrush = gdi32DLL.NewProc("CreateSolidBrush")
)

// The adapter tables keep the native list view, but the default selection fill
// (a flat light gray, nearly identical to the alternating row color) is hard to
// tell apart from an unselected row, and the native scroll bars are drawn
// whenever the content briefly measures taller than the table. polishNICTable
// makes the selected row an obvious accent color and hides the scroll bars
// while keeping scrolling by wheel and keyboard.

var (
	accentBG   = walk.RGB(214, 234, 248)
	accentInk  = walk.RGB(0, 76, 110)
	accentEdge = walk.RGB(0, 112, 155)

	// tableNoScrollStyles are the window style bits removed from both list
	// views so no scroll bar can ever be drawn. The wheel and keyboard still
	// scroll because the list view keeps its virtual item count.
	tableNoScrollStyles = [...]int32{win.WS_VSCROLL, win.WS_HSCROLL}
)

// tableAccent records the two list views a walk TableView is built from.
// TableView has no exported access to them, so they are located as child
// windows after creation. The record also keeps the previous window
// procedures of the two list views and their headers.
type tableAccent struct {
	tv      *walk.TableView
	fill    *walk.SolidColorBrush
	edge    *walk.SolidColorBrush
	oldProc [2]uintptr
	lv      [2]win.HWND
	n       int
}

var (
	tableAccentMu   sync.Mutex
	tableAccentByLV = map[win.HWND]*tableAccent{}

	tableAccentWndProc = syscall.NewCallback(tableAccentWndProcImpl)
)

// polishNICTable applies the accent selection and the scrollbar policy to tv.
// Call it after the TableView was created, when its native children exist.
// Calling it again on the same table is a no-op.
func polishNICTable(tv *walk.TableView) {
	if tv == nil {
		return
	}
	h := tv.Handle()
	tableAccentMu.Lock()
	for _, d := range tableAccentByLV {
		if d.tv != nil && d.tv.Handle() == h {
			tableAccentMu.Unlock()
			return
		}
	}
	tableAccentMu.Unlock()

	d := &tableAccent{tv: tv}
	n := 0
	for child := win.GetWindow(h, win.GW_CHILD); child != 0 && n < 2; child = win.GetWindow(child, win.GW_HWNDNEXT) {
		if classNameOf(child) != "SysListView32" {
			continue
		}
		d.lv[n] = child
		n++
	}
	if n == 0 {
		return
	}

	if fill, err := walk.NewSolidColorBrush(accentBG); err == nil {
		d.fill = fill
	}
	if edge, err := walk.NewSolidColorBrush(accentEdge); err == nil {
		d.edge = edge
	}

	for i, h := range d.lv[:n] {
		proc := win.SetWindowLongPtr(h, win.GWLP_WNDPROC, tableAccentWndProc)
		if proc == 0 {
			for j := 0; j < i; j++ {
				if win.SetWindowLongPtr(d.lv[j], win.GWLP_WNDPROC, d.oldProc[j]) != 0 {
					dropTableAccent(d, j)
				}
			}
			if i == 0 {
				dropTableAccent(d, -1)
			}
			return
		}
		tableAccentMu.Lock()
		d.oldProc[i] = proc
		d.n++
		tableAccentByLV[h] = d
		tableAccentMu.Unlock()
	}
	for i := range d.lv[:n] {
		style := win.GetWindowLong(d.lv[i], win.GWL_STYLE)
		for _, bit := range tableNoScrollStyles {
			style &^= bit
		}
		win.SetWindowLong(d.lv[i], win.GWL_STYLE, style)
		win.SetWindowPos(d.lv[i], 0, 0, 0, 0, 0, win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_NOACTIVATE|win.SWP_FRAMECHANGED)
		// Repaint the column header once after the style change; the header
		// is otherwise only painted on the first resize (a walk/ListView
		// quirk) and can show up blank on the initial layout.
		if hdr := win.HWND(win.SendMessage(d.lv[i], win.LVM_GETHEADER, 0, 0)); hdr != 0 {
			win.InvalidateRect(hdr, nil, true)
			win.UpdateWindow(hdr)
		}
	}
	_ = tv.Invalidate()
}

func classNameOf(h win.HWND) string {
	buf := make([]uint16, 64)
	n, err := win.GetClassName(h, &buf[0], len(buf))
	if err != nil || n <= 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

func tableAccentOfLV(h win.HWND) *tableAccent {
	tableAccentMu.Lock()
	defer tableAccentMu.Unlock()
	return tableAccentByLV[h]
}

// Each child can be destroyed first. Release brushes only after the last one.
func dropTableAccent(d *tableAccent, index int) {
	tableAccentMu.Lock()
	if index >= 0 && tableAccentByLV[d.lv[index]] == d {
		delete(tableAccentByLV, d.lv[index])
		d.lv[index] = 0
		d.oldProc[index] = 0
		d.n--
	}
	if d.n != 0 {
		tableAccentMu.Unlock()
		return
	}
	fill, edge := d.fill, d.edge
	d.fill, d.edge = nil, nil
	tableAccentMu.Unlock()
	if fill != nil {
		fill.Dispose()
	}
	if edge != nil {
		edge.Dispose()
	}
}

func fillAccent(hdc win.HDC, rc *win.RECT, brush *walk.SolidColorBrush) {
	if hdc == 0 || rc == nil || brush == nil {
		return
	}
	// CreateSolidBrush takes a COLORREF value, not a LOGBRUSH pointer.
	h, _, _ := gdi32SolidBrush.Call(uintptr(win.COLORREF(brush.Color())))
	if h == 0 {
		return
	}
	defer win.DeleteObject(win.HGDIOBJ(h))
	user32FillRect.Call(uintptr(hdc), uintptr(unsafe.Pointer(rc)), h)
}

// tableAccentWndProcImpl subclasses both list views. It only intercepts the
// custom-draw notification; everything else goes to the original procedure.
func tableAccentWndProcImpl(hwnd win.HWND, msg uint32, wp, lp uintptr) uintptr {
	d := tableAccentOfLV(hwnd)
	if d == nil {
		return win.DefWindowProc(hwnd, msg, wp, lp)
	}
	index := 0
	if hwnd == d.lv[1] {
		index = 1
	}
	orig := d.oldProc[index]
	switch msg {
	case win.WM_NCDESTROY:
		if orig != 0 {
			win.SetWindowLongPtr(hwnd, win.GWLP_WNDPROC, orig)
		}
		dropTableAccent(d, index)
		return win.CallWindowProc(orig, hwnd, msg, wp, lp)
	case win.WM_WINDOWPOSCHANGED, win.WM_SIZE, win.WM_SETFONT:
		// The list view re-adds WS_VSCROLL/WS_HSCROLL whenever its content
		// math runs (LVM_SETITEMCOUNT, resize, font change). Strip the bits
		// again after the original handler so a scrollbar is never painted.
		result := win.CallWindowProc(orig, hwnd, msg, wp, lp)
		d.hideScrollBars(hwnd)
		return result
	case win.WM_PAINT:
		// Let the list view paint everything first (its own double-buffered
		// paint), then draw the accent band over the selected row. Drawing
		// inside the custom-draw notification is discarded by the buffered
		// themed list view, so the overlay goes on the window DC afterwards.
		result := win.CallWindowProc(orig, hwnd, msg, wp, lp)
		d.paintSelection(hwnd)
		return result
	}
	return win.CallWindowProc(orig, hwnd, msg, wp, lp)
}

// hideScrollBars strips WS_VSCROLL/WS_HSCROLL from the list view again. It is
// called after any message that could make the system list view recalculate
// its scroll ranges. Because the style bits are gone the scrollbar is never
// drawn, but wheel and keyboard scrolling still work (the virtual item count
// is untouched).
func (d *tableAccent) hideScrollBars(hwnd win.HWND) {
	style := win.GetWindowLong(hwnd, win.GWL_STYLE)
	stripped := style
	for _, bit := range tableNoScrollStyles {
		stripped &^= bit
	}
	if stripped == style {
		return
	}
	win.SetWindowLong(hwnd, win.GWL_STYLE, stripped)
	win.SetWindowPos(hwnd, 0, 0, 0, 0, 0, win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_NOACTIVATE|win.SWP_FRAMECHANGED)
}

// paintSelection overlays the accent background and left bar on every selected
// row of the list view. It runs after the list view's own paint, on the window
// DC, because the double-buffered themed list view discards anything drawn
// inside the custom-draw notification.
func (d *tableAccent) paintSelection(hwnd win.HWND) {
	rows := tableSelectedIndexes(hwnd)
	if len(rows) == 0 || d.fill == nil {
		return
	}
	hdc := win.GetDC(hwnd)
	if hdc == 0 {
		return
	}
	defer win.ReleaseDC(hwnd, hdc)
	for _, index := range rows {
		row := rowRect(hwnd, uintptr(index))
		if row == nil {
			continue
		}
		fillAccent(hdc, row, d.fill)
		if d.edge != nil {
			edge := *row
			edge.Right = edge.Left + 3
			fillAccent(hdc, &edge, d.edge)
		}
		// The overlay covers the row's text, so redraw each column's text on
		// top of the accent band.
		for col := int32(0); col < columnCount(hwnd); col++ {
			cell := cellRect(hwnd, index, col)
			if cell == nil {
				continue
			}
			if text := cellText(hwnd, index, col); text != "" {
				drawTextInCell(hdc, hwnd, cell, text, accentInk)
			}
		}
	}
}

// columnCount returns the number of columns of the list view's header.
func columnCount(hwnd win.HWND) int32 {
	hdr := win.HWND(win.SendMessage(hwnd, win.LVM_GETHEADER, 0, 0))
	if hdr == 0 {
		return 0
	}
	return int32(win.SendMessage(hdr, win.HDM_GETITEMCOUNT, 0, 0))
}

// cellRect returns the rectangle of one cell (row, column) in list view
// client coordinates. The column widths come from the list view itself.
func cellRect(hwnd win.HWND, row int, col int32) *win.RECT {
	rowRC := rowRect(hwnd, uintptr(row))
	if rowRC == nil {
		return nil
	}
	left := rowRC.Left
	for c := int32(0); c < col; c++ {
		left += int32(win.SendMessage(hwnd, win.LVM_GETCOLUMNWIDTH, uintptr(c), 0))
	}
	width := int32(win.SendMessage(hwnd, win.LVM_GETCOLUMNWIDTH, uintptr(col), 0))
	if width <= 0 {
		return nil
	}
	return &win.RECT{Left: left, Top: rowRC.Top, Right: left + width, Bottom: rowRC.Bottom}
}

// cellText returns the display text the list view shows for a cell. In the
// virtual-mode table the text is served by the model, so it is read back
// with LVM_GETITEMTEXT instead of duplicating the model lookup here.
func cellText(hwnd win.HWND, row int, col int32) string {
	buf := make([]uint16, 256)
	var item win.LVITEM
	item.IItem = int32(row)
	item.ISubItem = col
	item.PszText = &buf[0]
	item.CchTextMax = int32(len(buf))
	n := win.SendMessage(hwnd, win.LVM_GETITEMTEXT, uintptr(row), uintptr(unsafe.Pointer(&item)))
	if n <= 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

// drawTextInCell draws a single line of text inside rc with the list view's
// font and the given ink.
func drawTextInCell(hdc win.HDC, hwnd win.HWND, rc *win.RECT, text string, color walk.Color) {
	// DrawText format flags (not exported by the win package).
	const (
		dtVCenter    = 0x00000004
		dtSingleLine = 0x00000020
		dtNoPrefix   = 0x00000800
		dtEndEllips  = 0x00008000
	)
	utf16 := syscall.StringToUTF16(text)
	if hf := win.HFONT(win.SendMessage(hwnd, win.WM_GETFONT, 0, 0)); hf != 0 {
		win.SelectObject(hdc, win.HGDIOBJ(hf))
	}
	win.SetTextColor(hdc, win.COLORREF(uint32(color)))
	win.SetBkMode(hdc, win.TRANSPARENT)
	rect := *rc
	rect.Left += 4
	win.DrawTextEx(hdc, &utf16[0], int32(len(utf16)-1), &rect, uint32(dtVCenter|dtSingleLine|dtNoPrefix|dtEndEllips), nil)
}

func tableSelectedRow(hwnd win.HWND, item uintptr) bool {
	return win.SendMessage(hwnd, win.LVM_GETITEMSTATE, item, win.LVIS_SELECTED)&win.LVIS_SELECTED != 0
}

// lvmGetItemCount is LVM_GETITEMCOUNT (LVM_FIRST+4), not exported by the win
// package.
const lvmGetItemCount = win.LVM_FIRST + 4

// tableSelectedIndexes lists the selected row indexes of a single-selection
// list view (the tables use single selection).
func tableSelectedIndexes(hwnd win.HWND) []int {
	count := int(win.SendMessage(hwnd, lvmGetItemCount, 0, 0))
	var out []int
	for i := 0; i < count; i++ {
		if tableSelectedRow(hwnd, uintptr(i)) {
			out = append(out, i)
		}
	}
	return out
}

// rowRect returns the full-row rectangle (all columns) of item in list view
// client coordinates. The custom-draw rects are per-cell, so the row is
// measured directly.
func rowRect(hwnd win.HWND, item uintptr) *win.RECT {
	var r win.RECT
	r.Left = win.LVIR_BOUNDS
	if 0 == win.SendMessage(hwnd, win.LVM_GETITEMRECT, item, uintptr(unsafe.Pointer(&r))) {
		return nil
	}
	return &r
}
