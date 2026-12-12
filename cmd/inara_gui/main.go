package main

// inara_gui is a Fyne front-end for the server. Build with the
// `migrated_fynedo` tag so Fyne does not log its threading-model migration
// warning at startup:
//
//     go build -tags migrated_fynedo -o inara_gui ./cmd/inara_gui
//
// This is safe because the server (started/stopped by the Start/Stop
// button) runs in its own goroutine and never calls any Fyne API; all Fyne
// calls happen on the main/app goroutine.
//
// Everything written through the standard log package (log.Printf etc.) from
// any package (server, signaling, video, ...) is mirrored into the read-only
// text area at the bottom of the window, in addition to the terminal.

import (
	"context"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
	"github.com/electronstudio/desktop_remote_mobile_companion/server"
	"github.com/electronstudio/desktop_remote_mobile_companion/video"
	go_qr "github.com/piglig/go-qr"
)

// maxLogLines caps how many log lines the text area retains so it does not
// grow without bound over a long session.
const maxLogLines = 5000

// logView is an io.Writer that captures lines written via the standard log
// package and mirrors them into a Fyne text widget. It is safe for
// concurrent use: log output comes from many goroutines (HTTP handlers,
// WebRTC callbacks, the FFmpeg capture loop).
type logView struct {
	mu       sync.Mutex
	pending  string   // partial line not yet terminated by '\n'
	lines    []string // retained complete lines, capped at maxLogLines
	label    *widget.Label
	scroll   *container.Scroll
	notifyCh chan struct{} // capacity 1; coalesces bursts of log writes
}

func newLogView() *logView {
	l := widget.NewLabel("")
	l.Wrapping = fyne.TextWrapWord
	l.Selectable = true // allows selecting/copying log text

	lv := &logView{
		label:    l,
		scroll:   container.NewVScroll(l),
		notifyCh: make(chan struct{}, 1),
	}
	return lv
}

// Write implements io.Writer. The stdlib log package writes one line per
// call, but we buffer on '\n' anyway so partial writes cannot corrupt the
// display.
func (lv *logView) Write(p []byte) (int, error) {
	lv.mu.Lock()
	lv.pending += string(p)
	for {
		i := strings.IndexByte(lv.pending, '\n')
		if i < 0 {
			break
		}
		lv.lines = append(lv.lines, lv.pending[:i])
		lv.pending = lv.pending[i+1:]
	}
	if overflow := len(lv.lines) - maxLogLines; overflow > 0 {
		lv.lines = append([]string(nil), lv.lines[overflow:]...)
	}
	lv.mu.Unlock()

	// Non-blocking notify: if a flush is already pending, this burst will be
	// picked up by it.
	select {
	case lv.notifyCh <- struct{}{}:
	default:
	}
	return len(p), nil
}

// flushLoop runs in its own goroutine for the lifetime of the app. It waits
// for log activity, coalesces bursts, and applies the accumulated text to
// the widget on the Fyne main thread via fyne.Do.
func (lv *logView) flushLoop() {
	for range lv.notifyCh {
		lv.mu.Lock()
		text := strings.Join(lv.lines, "\n")
		lv.mu.Unlock()

		fyne.Do(func() {
			lv.label.SetText(text)
			lv.scroll.ScrollToBottom()
		})
	}
}

// driDevices returns the names of the device nodes in /dev/dri (e.g.
// "card1", "renderD128"), sorted, with the empty string prepended as the
// first option, meaning auto-detect. On any error (directory missing, e.g.
// on Windows) it returns just the auto-detect option so the GUI still works.
func driDevices() []string {
	names := []string{""}
	entries, err := os.ReadDir("/dev/dri")
	if err != nil {
		return names
	}
	for _, e := range entries {
		if e.IsDir() { // skip by-path/
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names[1:])
	return names
}

func main() {
	var cli server.CLI

	if err := server.LoadConfig(&cli); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	cli.DontRunSudo = true

	// NewWithID gives the app a stable unique ID (required by the Preferences
	// API and for a stable per-user config/cache directory). The app must be
	// created before any widget: creating/refreshing a widget looks up the
	// current app and panics if none exists yet.
	a := app.NewWithID("co.electronstudio.inara.gui")
	w := a.NewWindow("Inara - Desktop Remote Mobile Companion")

	// Mirror all standard log output (from any package) into the GUI text
	// area while keeping it on the terminal too.
	logs := newLogView()
	log.SetOutput(io.MultiWriter(os.Stderr, logs))
	go logs.flushLoop()

	// Configuration widgets. Each one writes the edited value into cli, which
	// the Start button captures when it launches the server.
	portEntry := widget.NewEntry()
	portEntry.SetText(strconv.Itoa(cli.Port))
	portEntry.OnChanged = func(s string) {
		if port, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			cli.Port = port
		}
		// Invalid input is ignored: cli keeps the last valid port, so a
		// half-typed value cannot break the server start.
	}

	// Listen address entry: empty (the default) makes the server listen on
	// all interfaces, exactly as before; a non-empty value binds it to that
	// single IP and is also used for the QR code / address label below.
	listenAddressEntry := widget.NewEntry()
	listenAddressEntry.SetPlaceHolder("all interfaces")
	if cli.ListenAddress != "" {
		listenAddressEntry.SetText(cli.ListenAddress)
	}
	listenAddressEntry.OnChanged = func(s string) {
		cli.ListenAddress = strings.TrimSpace(s)
	}

	// Passcode entry: NewPasswordEntry masks the text as it is typed (with a
	// reveal toggle). Prefilled from cli.Passcode, which CLIDefaults has
	// already populated from $INARA_PASSCODE when set. Empty disables
	// authentication.
	passcodeEntry := widget.NewPasswordEntry()
	passcodeEntry.SetPlaceHolder("none")
	if cli.Passcode != "" {
		passcodeEntry.SetText(cli.Passcode)
		passcodeEntry.Refresh() // ensure the prefilled text renders masked
	}
	passcodeEntry.OnChanged = func(s string) {
		cli.Passcode = s
	}

	videoSourceSelect := widget.NewSelect([]string{"kmsgrab", "x11grab", "pipewire", "none"}, func(s string) {
		cli.VideoSource = s
	})
	videoSourceSelect.SetSelected(cli.VideoSource)
	// On Windows the capture source is always ddagrab (there is no kmsgrab /
	// x11grab / pipewire), so the dropdown is disabled and forced to "none"-safe no-op
	// semantics: the server ignores VideoSource there entirely. Display that
	// with a ddagrab selection so the log line and this widget agree.
	if runtime.GOOS == "windows" {
		videoSourceSelect.Options = []string{"ddagrab"}
		videoSourceSelect.SetSelected("ddagrab")
		videoSourceSelect.Disable()
	}

	// The encoder choices are platform-specific (Windows adds the
	// D3D11-capable amf/mf hardware encoders), so they come from the video
	// package rather than being hard-coded here.
	encoders := video.EncoderLabels()
	labels := slices.Collect(maps.Keys(encoders))
	labels = append(labels, "auto")
	videoEncoderSelect := widget.NewSelect(labels, func(s string) {
		cli.VideoEncoder = encoders[s]
		//log.Print("selected")
		//log.Print(cli.VideoEncoder)
		//log.Print(s)
		//log.Print(encoders)
	})
	if cli.VideoEncoder == "" {
		cli.VideoEncoder = "auto" // "" is accepted by the server but display the canonical name
	}
	videoEncoderSelect.SetSelected(cli.VideoEncoder)

	// Display selector ("Display num"): "auto" is stored as -1 in
	// cli.VideoDisplay, exactly like the CLI default. On Linux it enumerates
	// the active displays on the selected DRM card (one row per display, in
	// the reading order of --video-display), re-populating when the card
	// selection changes; if enumeration fails (e.g. unreadable card) the
	// dropdown shows only "auto" plus the saved number verbatim, and the
	// server validates the index when the capture pipeline is built. On
	// Windows ddagrab's output_idx is passed through directly (no DXGI
	// enumeration), so a fixed list 0..4 is offered instead (0 = primary
	// display).
	const videoDisplayAuto = "auto"
	displayCardPath := func() string {
		if cli.VideoCard != "" {
			return cli.VideoCard
		}
		for _, name := range driDevices() {
			if name != "" {
				return "/dev/dri/" + name
			}
		}
		return ""
	}
	videoDisplaySelect := widget.NewSelect([]string{videoDisplayAuto}, func(s string) {
		if s == videoDisplayAuto {
			cli.VideoDisplay = -1
		} else if idx, err := strconv.Atoi(strings.SplitN(s, ":", 2)[0]); err == nil {
			cli.VideoDisplay = idx
		}
	})
	refreshDisplayOptions := func() {
		var rows []string
		if runtime.GOOS == "windows" {
			// No DXGI enumeration: the number goes straight to ddagrab's
			// output_idx, so offer a fixed 0..4 list (0 = primary display).
			for i := 0; i <= 4; i++ {
				rows = append(rows, strconv.Itoa(i))
			}
		} else if path := displayCardPath(); path != "" {
			if disps, err := video.Displays(path); err == nil {
				for _, d := range disps {
					rows = append(rows, fmt.Sprintf("%d: %s %dx%d", d.Index, d.Name, d.W, d.H))
				}
			}
		}
		opts := append([]string{videoDisplayAuto}, rows...)
		videoDisplaySelect.Options = opts
		videoDisplaySelect.Refresh()
		// Re-select the row matching cli.VideoDisplay, which at startup holds
		// the value loaded from the config file (LoadConfig runs before the
		// widgets are built) and later the user's current choice — so the
		// saved display survives a GUI restart and is preserved across card
		// changes (the index is per-card, exactly like the CLI flag). When
		// the saved index has no matching row (enumeration failed, or it is
		// out of range), keep it verbatim as the closed dropdown's text so it
		// is neither lost nor silently rewritten; picking any row (or auto)
		// replaces it.
		if cli.VideoDisplay >= 0 && cli.VideoDisplay+1 < len(opts) {
			videoDisplaySelect.SetSelected(opts[cli.VideoDisplay+1])
		} else if cli.VideoDisplay >= 0 {
			videoDisplaySelect.Selected = strconv.Itoa(cli.VideoDisplay)
			videoDisplaySelect.Refresh()
		} else {
			videoDisplaySelect.SetSelected(videoDisplayAuto)
		}
	}
	refreshDisplayOptions()

	// Video card selector: every device node in /dev/dri, enumerated once at
	// startup. The first option is auto-detect, stored as "" in cli.VideoCard
	// (an empty string would render as a blank dropdown row, so it is
	// displayed as "auto-detect" instead).
	const videoCardAuto = "auto-detect"
	cardOptions := make([]string, 0, 8)
	for _, name := range driDevices() {
		if name == "" {
			cardOptions = append(cardOptions, videoCardAuto)
		} else {
			cardOptions = append(cardOptions, name)
		}
	}
	videoCardSelect := widget.NewSelect(cardOptions, func(s string) {
		if s == videoCardAuto {
			cli.VideoCard = ""
		} else {
			cli.VideoCard = "/dev/dri/" + s
		}
		// The display list depends on the card.
		refreshDisplayOptions()
	})
	videoCardSelect.SetSelected(videoCardAuto)
	// ddagrab has no DRM card to select (it picks its own D3D11 device), but
	// the display (output_idx) is still user-selectable.
	if runtime.GOOS == "windows" {
		videoCardSelect.Disable()
	}

	// Video FPS entry: like the port entry, invalid or non-positive input is
	// silently ignored so a half-typed value cannot break the server start.
	videoFpsEntry := widget.NewEntry()
	videoFpsEntry.SetText(strconv.Itoa(cli.VideoFps))
	videoFpsEntry.OnChanged = func(s string) {
		if fps, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && fps > 0 {
			cli.VideoFps = fps
		}
	}

	// Video QP entry: same invalid-input handling as the FPS entry. The
	// HintText on the form item below explains the option (Fyne 2.8 has no
	// hover tooltips; SetTooltip arrives in Fyne 3).
	videoQpEntry := widget.NewEntry()
	videoQpEntry.SetText(strconv.Itoa(cli.VideoQP))
	videoQpEntry.OnChanged = func(s string) {
		if qp, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && qp > 0 {
			cli.VideoQP = qp
		}
	}

	// The QP form item is built separately so its HintText (a short
	// explanation rendered under the entry, the closest thing to a tooltip in
	// Fyne 2.8) can be set.
	videoQpItem := widget.NewFormItem("Video QP", videoQpEntry)
	videoQpItem.HintText = "Encoder quality - lower is higher quality and higher latency."

	intelFastCheck := widget.NewCheck("Intel GPU fast mode", func(on bool) {
		cli.VideoIntelFast = on
	})
	intelFastCheck.SetChecked(cli.VideoIntelFast)

	dontGrabCheck := widget.NewCheck("Don't grab mouse", func(on bool) {
		cli.DontGrabMouse = on
	})
	dontGrabCheck.SetChecked(cli.DontGrabMouse)

	form := widget.NewForm(
		widget.NewFormItem("Port", portEntry),
		widget.NewFormItem("Listen address", listenAddressEntry),
		widget.NewFormItem("Passcode", passcodeEntry),
		widget.NewFormItem("Video source", videoSourceSelect),
		widget.NewFormItem("Video encoder", videoEncoderSelect),
		widget.NewFormItem("Video card", videoCardSelect),
		widget.NewFormItem("Display num", videoDisplaySelect),
		widget.NewFormItem("Video FPS", videoFpsEntry),
		videoQpItem,
	)

	qrContainer := container.NewVBox()
	ipLabel := widget.NewLabelWithStyle("", fyne.TextAlignCenter, fyne.TextStyle{Bold: true})

	// srv is the running server, nil while stopped. It is only touched on the
	// Fyne main thread (the button callback and fyne.Do closures), so it needs
	// no lock.
	var srv *server.Server

	// setConfigEnabled toggles the configuration widgets while the server
	// runs: the running server has already captured cli, so edits would have
	// no effect and suggest otherwise. Widgets that are meaningless on Windows
	// stay disabled there.
	setConfigEnabled := func(enabled bool) {
		set := func(w fyne.Disableable) {
			if enabled {
				w.Enable()
			} else {
				w.Disable()
			}
		}
		set(portEntry)
		set(listenAddressEntry)
		set(passcodeEntry)
		set(videoEncoderSelect)
		set(videoFpsEntry)
		set(videoQpEntry)
		set(videoDisplaySelect)
		if runtime.GOOS != "windows" {
			set(videoSourceSelect)
			set(videoCardSelect)
			set(intelFastCheck)
			set(dontGrabCheck)
		}
	}

	start := widget.NewButton("Start", nil)
	start.OnTapped = func() {
		if srv != nil {
			// Stop: shut the server down in the background so the window stays
			// responsive. When s.Run returns (below), the UI is reset so the
			// server can be started again.
			s := srv
			start.Disable()
			start.SetText("Stopping…")
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := s.Shutdown(ctx); err != nil {
					log.Printf("server shutdown: %v", err)
				}
			}()
			return
		}

		s, err := server.New(cli)
		if err != nil {
			log.Printf("server setup failed: %v", err)
			return
		}
		srv = s
		start.SetText("Stop")
		setConfigEnabled(false)

		// The QR code should point at the address clients can reach: when the
		// server binds to a specific --listen-address that is the address;
		// otherwise pick the most likely LAN IP as before.
		u := ""
		if cli.ListenAddress != "" {
			u = fmt.Sprintf("https://%s:%d", cli.ListenAddress, cli.Port)
		} else {
			ips := server.LocalIPs(true)
			bestIp := ips[0]
			for _, ip := range ips {
				if strings.HasPrefix(ip, "192.168") {
					bestIp = ip
					break
				}
			}
			u = fmt.Sprintf("https://%s:%d", bestIp, cli.Port)
		}

		ipLabel.SetText("Server address: " + u)

		if qr, err := go_qr.EncodeText(u, go_qr.Low); err != nil {
			log.Printf("QR code generation failed: %v", err)
		} else if i, err := qr.ToImage(go_qr.NewQrCodeImgConfig(12, 4) /* scale=12px, border=4 modules */); err != nil {
			log.Printf("QR code rendering failed: %v", err)
		} else {
			qrCode := canvas.NewImageFromImage(i)
			qrCode.FillMode = canvas.ImageFillOriginal
			qrContainer.RemoveAll()
			qrContainer.Add(qrCode)
		}

		// Run the server in the background so the window stays responsive.
		// When it exits (Stop button pressed or a listener error) reset the UI
		// so the server can be started again with fresh settings.
		go func() {
			err := s.Run()
			fyne.Do(func() {
				if err != nil {
					log.Printf("server exited: %v", err)
				}
				srv = nil
				setConfigEnabled(true)
				start.SetText("Start")
				start.Enable()
			})
		}()
	}

	// saveAndExit persists the current configuration values and exits, after
	// shutting the server down gracefully (exiting abruptly mid-capture is
	// exactly what we want to avoid: it can crash the Wayland compositor).
	// Shared by the window-close handler and the permission-fix restart.
	saveAndExit := func() {
		if err := server.SaveConfig(&cli); err != nil {
			log.Printf("saving config: %v", err)
		}
		if srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := srv.Shutdown(ctx); err != nil {
				log.Printf("server shutdown: %v", err)
			}
		}
		os.Exit(0)
	}

	fixPermissions := widget.NewButton("Fix permissions (restart required)", nil)

	fixPermissions.OnTapped = func() {
		executable, err := os.Executable()
		if err != nil {
			fmt.Printf("Error determining executable path: %v\n", err)
			return
		}
		fmt.Printf("Fixing permissions: %s\n", executable)
		go func() {
			cmd := exec.Command("pkexec", "/sbin/setcap", "cap_sys_admin,cap_dac_override,cap_setpcap=p", executable)
			err = cmd.Run()
			if err == nil {
				saveAndExit()
			}
		}()
	}

	// low-power is a h264_vaapi-only option; it has no effect on Windows.
	if runtime.GOOS == "windows" {
		intelFastCheck.Disable()
		fixPermissions.Disable()
		dontGrabCheck.Disable()
	}

	checks := container.NewHBox(intelFastCheck, dontGrabCheck)

	// Tabbed layout: the Server tab holds the run-time widgets (address, QR
	// code, start/stop, permissions fix and the log view, which fills the
	// remaining space); the Options tab holds the configuration widgets.
	serverTop := container.NewVBox(ipLabel, qrContainer, start)

	if runtime.GOOS == "linux" {
		executable, err := os.Executable()
		if err == nil {
			output, err := exec.Command("getcap", executable).Output()
			if err == nil {
				if strings.Contains(string(output), "cap_dac_override,cap_setpcap,cap_sys_admin=p") {
					fixPermissions.Text = "Permissions OK"
					fixPermissions.Disable()
				}
				serverTop.Add(fixPermissions)
			}
		}
	}

	serverTab := container.NewBorder(serverTop, nil, nil, nil, logs.scroll)
	optionsTab := container.NewVBox(form, checks)

	tabs := container.NewAppTabs(
		container.NewTabItem("Server", serverTab),
		container.NewTabItem("Options", optionsTab),
	)

	w.SetContent(tabs)
	w.Resize(fyne.NewSize(400, 800))

	// Closing the window shuts the server down gracefully first: each active
	// session's FFmpeg capture pipeline closes cleanly instead of the process
	// dying mid-capture, which can crash the Wayland compositor.
	w.SetOnClosed(saveAndExit)

	w.ShowAndRun()
}
