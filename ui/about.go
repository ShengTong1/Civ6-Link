package ui

import (
	"civlink/core/inject"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"golang.org/x/sys/windows"
)

// Product info shown on the about page. The version is mirrored in
// winres/winres.json (2.0.3.0) and README.md; TestAboutVersionMatchesResource
// keeps the three values in sync. At runtime the executable's own version
// resource wins when it can be read, so a rebuilt binary never shows a stale
// number.
const (
	appVersion       = "2.0.3"
	appTagline       = "文明 VI 局域网 / IPv6 直连 / 云中继联机助手"
	appDescription   = "为《文明 VI》多人模式提供局域网联机、IPv6 直连与云中继房间的 Windows 桌面工具。"
	appLicense       = "MIT License · 源码公开，允许修改与再分发"
	appCopyright     = "© 2026 shengtong · CivLink 项目与贡献者"
	appAuthor        = "作者与维护：shengtong（项目主理人）"
	appUpstream      = "致谢：xaxys/injciv6 v0.4.1（网络工具、邀请编码与状态协议的上游实现）"
	appThirdParty    = "第三方：Go · lxn/walk · lxn/win · MinHook（Tsuda Kageyu）· Zig 运行时"
	appAcknowledg    = "感谢 CivLink 社区玩家的反馈与测试，本页面列出的版权归属于各自作者。"
	appHomePage      = "项目主页：github.com/CivLink-Next/CivLink"
	appUpstreamPage  = "上游项目：github.com/xaxys/injciv6"
	appLicenseNotice = "引用与致谢完整清单见发行包 NOTICE.txt 与 docs/OVERLAY-LICENSES.txt。"
	appHookRef       = "联机组件接口：injciv6 v0.4.1 · IPC ABI 3"
)

// aboutPanel is the in-window "关于" page. It replaces the tab widget area
// (the tabs and the settings drawer are hidden while it is open) and offers a
// "返回" button that restores whatever was visible before. It is not a fourth
// play tab: the tab widget keeps exactly the three direct/cloud pages.
type aboutPanel struct {
	drawer, version *walk.Label
	back            *walk.PushButton
	page            *walk.Composite
	open            bool

	// What was visible before the about page opened, so 返回 restores it.
	prevTabs     bool
	prevSettings bool
	prevButton   string

	// UI state is only touched from the window thread.
	app *app
}

// aboutLines is the ordered copy of the about page, one entry per Label. It is
// kept as data so the layout and its test read the same source.
func aboutLines() []string {
	return []string{
		appDescription,
		appTagline,
		appAuthor,
		appCopyright,
		appLicense,
		appUpstream,
		appHookRef,
		appThirdParty,
		appAcknowledg,
		appLicenseNotice,
		appHomePage,
		appUpstreamPage,
	}
}

// aboutPage builds the about page widget tree. It is placed in the main window
// right after the settings drawer, hidden until the top-bar "关于" button is
// clicked.
func (a *app) aboutPage() Composite {
	p := &a.about
	rows := []Widget{
		heading("关于 CivLink", 13),
		Label{AssignTo: &p.version, TextColor: ink, Font: Font{Family: "Microsoft YaHei UI", PointSize: 10, Bold: true}},
	}
	for _, text := range aboutLines() {
		rows = append(rows, Label{Text: text, TextColor: dim, MinSize: Size{Height: 20}, MaxSize: Size{Height: 20}})
	}
	rows = append(rows,
		VSpacer{},
		bar(PushButton{AssignTo: &p.back, Text: "← 返回", MinSize: Size{Width: 96}, OnClicked: a.closeAbout}, HSpacer{}),
	)
	return Composite{AssignTo: &p.page, Visible: false, StretchFactor: 1,
		Layout: VBox{Margins: Margins{Left: 5, Top: 5, Right: 5, Bottom: 5}}, Children: []Widget{roundedCard(rows...)}}
}

// mount remembers the app on the panel.
func (p *aboutPanel) mount(a *app) { p.app = a }

// toggleAbout opens or closes the about page from the top bar button.
func (a *app) toggleAbout() {
	if a.about.open {
		a.closeAbout()
		return
	}
	a.openAbout()
}

// openAbout shows the about page in place of the tab widget and settings
// drawer, remembering the state so closeAbout can restore it exactly. While
// a session transition is running the page is still reachable, but the
// controls behind it are simply restored untouched on return.
func (a *app) openAbout() {
	p := &a.about
	if p.open || p.page == nil {
		return
	}
	p.open = true
	p.prevTabs = a.tabs.Visible()
	p.prevSettings = a.settings.drawer.Visible()
	p.prevButton = a.settingsButton.Text()
	p.updateVersion()
	a.tabs.SetVisible(false)
	a.settings.drawer.SetVisible(false)
	p.page.SetVisible(true)
	a.aboutButton.SetText("关闭关于")
	a.settingsButton.SetText("⚙ 设置")
}

// closeAbout hides the about page and restores the tab widget and, when it was
// open before, the settings drawer.
func (a *app) closeAbout() {
	p := &a.about
	if !p.open || p.page == nil {
		return
	}
	p.open = false
	p.page.SetVisible(false)
	a.tabs.SetVisible(p.prevTabs || !p.prevSettings)
	a.settings.drawer.SetVisible(p.prevSettings)
	a.settingsButton.SetText(p.prevButton)
	a.aboutButton.SetText("关于")
}

// aboutVisible reports whether the about page is the visible main area.
func (a *app) aboutVisible() bool { return a.about.open }

// aboutVersionLine renders the version line shown on the about page. The
// executable's version resource, when present, wins so a rebuild shows its
// real version; otherwise the compiled-in appVersion is used.
func aboutVersionLine(exeVersion string) string {
	v := appVersion
	if exeVersion != "" {
		v = exeVersion
	}
	return "版本 " + v + " · " + runtime.GOOS + "-" + runtime.GOARCH
}

// VersionText returns the version line shown on the about page, for example
// "版本 2.0.3 · windows-amd64".
func (p *aboutPanel) VersionText() string { return aboutVersionLine(p.exeVersion()) }

func (p *aboutPanel) updateVersion() {
	if p.version == nil {
		return
	}
	_ = p.version.SetText("CivLink " + p.VersionText())
}

// exeVersion reads the FileVersion from the running executable's version
// resource. It returns "" when the resource is unavailable, for example in
// tests or when built without resources.
func (p *aboutPanel) exeVersion() string { return exeFileVersion() }

var (
	versionDLL      = windows.NewLazySystemDLL("version.dll")
	getFileVersion  = versionDLL.NewProc("GetFileVersionInfoW")
	getFileInfoSize = versionDLL.NewProc("GetFileVersionInfoSizeW")

	cachedExeVer   atomic.Value // string
	exeVersionOnce bool
	exePathForVer  = os.Executable
)

func exeFileVersion() string {
	if !exeVersionOnce {
		exeVersionOnce = true
		cachedExeVer.Store(readExeFileVersion())
	}
	v, _ := cachedExeVer.Load().(string)
	return v
}

func readExeFileVersion() string {
	path, err := exePathForVer()
	if err != nil || path == "" {
		return ""
	}
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	var handle uint32
	size, _, _ := getFileInfoSize.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&handle)))
	if size == 0 {
		return ""
	}
	buf := make([]byte, size)
	ok, _, _ := getFileVersion.Call(uintptr(unsafe.Pointer(ptr)), 0, uintptr(size), uintptr(unsafe.Pointer(&buf[0])))
	if ok == 0 {
		return ""
	}
	return parseFileVersion(buf)
}

// parseFileVersion turns the VS_FIXEDFILEINFO block of a version resource into
// "major.minor.build" (a zero fourth component is dropped, which is how
// CivLink's 2.0.3.0 resource is written).
func parseFileVersion(buf []byte) string {
	const fixedOffset = 0x34
	if len(buf) < fixedOffset+16 {
		return ""
	}
	le := func(i int) uint32 {
		return uint32(buf[i]) | uint32(buf[i+1])<<8 | uint32(buf[i+2])<<16 | uint32(buf[i+3])<<24
	}
	if le(fixedOffset) != 0xFEEF04BD {
		return ""
	}
	fileMS, fileLS := le(fixedOffset+8), le(fixedOffset+12)
	parts := []string{itoa(int(fileMS >> 16)), itoa(int(fileMS & 0xFFFF)), itoa(int(fileLS >> 16))}
	if build := int(fileLS & 0xFFFF); build != 0 {
		parts = append(parts, itoa(build))
	}
	out := parts[0]
	for _, s := range parts[1:] {
		out += "." + s
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// inject.DLLName is referenced so the about page's hook reference stays tied
// to the bundled helper the app actually loads.
var _ = inject.DLLName
