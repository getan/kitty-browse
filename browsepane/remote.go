package browsepane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/getan/kitty-browse/browserhost"
	"github.com/getan/kitty-browse/internal/action"
	"github.com/getan/kitty-browse/internal/control"
	"github.com/getan/kitty-browse/internal/history"
	"github.com/getan/kitty-browse/internal/host"
	"github.com/getan/kitty-browse/internal/render"
	"github.com/getan/kitty-browse/internal/screenshot"
	"github.com/getan/kitty-browse/internal/term"
	"github.com/getan/kitty-browse/internal/ui"
)

type remotePane struct {
	view        *browserhost.RemoteView
	sendInput   func(context.Context, browserhost.OperatorInput) error
	info        action.Info
	model       *ui.Model
	screen      *term.Screen
	store       *history.Store
	shown       action.Target
	drag        action.Target
	dragX       float64
	dragY       float64
	pageFocused bool
	inputStatus string
}

// A trusted parent may have already released this pane's exact owner lease.
// Query its receipt only; never send another quit after an ambiguous close.
func ownerAlreadyReleased(view *browserhost.RemoteView) bool {
	if view == nil || !view.Owns() {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	state, err := view.OwnerOutcome(ctx)
	return err == nil && (state == "closing" || state == "detached")
}

// sharedIdleFooter is the shared pane's idle legend. It deliberately says
// "Automation idle" rather than "Manual input ready": the latter reads like a
// promise that any terminal input is accepted, while the pane's real contract
// is that no automatic action is running. Ctrl+O hands the current URL to the
// system browser without creating another browser view.
const sharedIdleFooter = "Automation idle · manual page input available · Ctrl+O external · Ctrl+L address · Ctrl+Q close"

func (p *remotePane) activeTarget() action.Target {
	for _, tab := range p.info.Tabs {
		if tab.ID == p.info.ActiveTabID && tab.TargetID != "" {
			return action.Target{BrowserID: p.info.BrowserID, TabID: tab.ID, TargetID: tab.TargetID}
		}
	}
	return action.Target{}
}

func (p *remotePane) pageReady() bool {
	return p.shown.TargetID != "" && p.shown == p.activeTarget()
}

func (p *remotePane) refresh(ctx context.Context) error {
	raw, err := control.Info(ctx, p.view.Socket)
	if err != nil {
		return err
	}
	var info action.Info
	if err := json.Unmarshal(raw, &info); err != nil {
		return err
	}
	if info.BrowserID != p.view.BrowserID {
		return errors.New("view endpoint changed identity")
	}
	p.info = info
	p.model.Tabs = nil
	for i, tab := range p.info.Tabs {
		p.model.Tabs = append(p.model.Tabs, ui.TabInfo{Title: tab.Title, URL: tab.URL})
		if tab.Active {
			p.model.ActiveTab = i
			if p.model.URL != tab.URL {
				p.model.SetURL(tab.URL)
			}
		}
	}
	return nil
}

func (p *remotePane) chrome(ctx context.Context, name string, params any, tabID string) error {
	target := action.Target{BrowserID: p.view.BrowserID}
	for _, tab := range p.info.Tabs {
		if tab.ID == tabID {
			target.TabID, target.TargetID = tab.ID, tab.TargetID
		}
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(action.Request{ID: "operator", Action: name, Params: paramsJSON, Target: target, TimeoutMS: 15000})
	if err != nil {
		return err
	}
	op, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	out, err := p.view.OperatorAction(op, raw)
	if err != nil {
		return err
	}
	var response action.Response
	if err := json.Unmarshal(out, &response); err != nil {
		return err
	}
	if !response.OK {
		if response.Error != nil {
			return response.Error
		}
		return errors.New("operator action failed")
	}
	return nil
}

func (p *remotePane) input(ctx context.Context, target action.Target, in browserhost.OperatorInput) error {
	in.BrowserID, in.TabID, in.TargetID = target.BrowserID, target.TabID, target.TargetID
	op, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	return p.sendInput(op, in)
}

func (p *remotePane) endDrag(ctx context.Context) {
	if p.drag.TargetID == "" {
		return
	}
	target := p.drag
	p.drag = action.Target{}
	// Release an existing gesture on its original tab; never replay a press.
	if err := p.input(ctx, target, browserhost.OperatorInput{Kind: "pointer-cancel", X: p.dragX, Y: p.dragY}); err != nil {
		p.inputStatus = "Pointer release unavailable; click the page again"
	}
}

func (p *remotePane) capture(ctx context.Context, target action.Target) ([]byte, error) {
	if target.TargetID == "" {
		return nil, errors.New("no active tab")
	}
	// Unlike /screenshot, the typed capture binds the tab before it runs.
	raw, _ := json.Marshal(action.Request{ID: "pane-frame", Action: "screenshot", Target: target, TimeoutMS: 2000})
	raw, err := control.Action(ctx, p.view.Socket, raw)
	if err != nil {
		return nil, err
	}
	var reply action.Response
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, err
	}
	if !reply.OK {
		return nil, errors.New("page image unavailable")
	}
	if reply.Meta.BrowserID != target.BrowserID || reply.Meta.TabID != target.TabID || reply.Meta.TargetID != target.TargetID {
		return nil, errors.New("page image target changed")
	}
	var result struct {
		Data []byte `json:"data"`
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil || len(result.Data) == 0 {
		return nil, errors.New("invalid page image")
	}
	return result.Data, nil
}

func (p *remotePane) status(ctx context.Context) (host.InteractionState, error) {
	var state host.InteractionState
	raw, _ := json.Marshal(action.Request{ID: "pane-status", Action: "interaction.status", Target: action.Target{BrowserID: p.view.BrowserID}})
	raw, err := control.Action(ctx, p.view.Socket, raw)
	if err != nil {
		return state, err
	}
	var reply action.Response
	if json.Unmarshal(raw, &reply) != nil || !reply.OK || json.Unmarshal(reply.Result, &state) != nil || state.BrowserID != p.view.BrowserID {
		return state, errors.New("interaction status unavailable")
	}
	return state, nil
}

func (p *remotePane) pageInput(ctx context.Context, in browserhost.OperatorInput, target action.Target) bool {
	if err := p.input(ctx, target, in); err != nil {
		// Don't show raw transport or Chromium errors from input handling.
		p.inputStatus = "Page input not confirmed; check the page before trying again"
		return false
	}
	p.inputStatus = ""
	return true
}

func (p *remotePane) pageMouse(ctx context.Context, g term.Geometry, mouse term.MouseEvent) {
	if mouse.WheelX != 0 || mouse.Button != 0 && mouse.Wheel == 0 && !mouse.Motion {
		return
	}
	if p.drag.TargetID != "" && mouse.Wheel == 0 && (mouse.Motion || !mouse.Press) {
		x, y, ok := g.CellToPixelClamped(mouse.Col, mouse.Row)
		if !ok || !p.pageReady() || p.drag != p.shown {
			p.endDrag(ctx)
			return
		}
		kind := "pointer-move"
		if !mouse.Motion {
			kind = "pointer-up"
			p.drag = action.Target{}
		}
		target := p.shown
		p.dragX, p.dragY = x, y
		p.pageInput(ctx, browserhost.OperatorInput{Kind: kind, X: x, Y: y}, target)
		return
	}
	if !mouse.Press || mouse.Motion {
		return
	}
	x, y, inside := g.CellToPixel(mouse.Col, mouse.Row)
	if !inside || !p.pageReady() {
		return
	}
	in := browserhost.OperatorInput{Kind: "pointer-down", X: x, Y: y}
	if mouse.Wheel != 0 {
		in.Kind, in.DeltaY = "scroll", scrollPixels(g, mouse.Wheel, 2)
		p.pageInput(ctx, in, p.shown)
		return
	}
	p.endDrag(ctx)
	if p.pageInput(ctx, in, p.shown) {
		p.model.HandleMouse(g.Cols, mouse) // leave address editing on a page press
		p.model.FocusPage()
		p.pageFocused = true
		p.drag, p.dragX, p.dragY = p.shown, x, y
	}
}

func (p *remotePane) footerKey(ev term.Event) (ui.Action, bool) {
	// After a page click, Tab belongs to the page even during a pause.
	// The footer is still available by mouse or the explicit Ctrl+G shortcut.
	if ev.Kind == term.KeyMouse || ev.Kind == term.KeyCellPixels || (p.pageFocused && ev.Kind == term.KeyTab) {
		return ui.Action{}, false
	}
	return p.model.HandleFooterKey(ev)
}

func (p *remotePane) openExternal(ctx context.Context) error {
	raw := strings.TrimSpace(p.model.URL)
	if raw == "" {
		return errors.New("no page URL is available")
	}
	op, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	return openExternalURL(op, raw)
}

func (p *remotePane) command(ctx context.Context, command ui.Action) error {
	active := p.info.ActiveTabID
	switch command.Kind {
	case ui.ActionNavigate:
		return p.chrome(ctx, "navigate", map[string]string{"url": command.URL}, active)
	case ui.ActionNewTab:
		return p.chrome(ctx, "tab.new", map[string]string{"url": "about:blank"}, "")
	case ui.ActionSelectTab, ui.ActionCloseTab:
		if command.Index < 0 || command.Index >= len(p.info.Tabs) {
			return errors.New("selected tab is unavailable")
		}
		name := "tab.activate"
		if command.Kind == ui.ActionCloseTab {
			name = "tab.close"
		}
		id := p.info.Tabs[command.Index].ID
		return p.chrome(ctx, name, map[string]string{"tabId": id}, id)
	case ui.ActionBack:
		return p.chrome(ctx, "back", map[string]any{}, active)
	case ui.ActionForward:
		return p.chrome(ctx, "forward", map[string]any{}, active)
	case ui.ActionReload:
		return p.chrome(ctx, "reload", map[string]any{}, active)
	case ui.ActionResumeAutomation:
		p.model.Status = "Resuming automation…"
		p.model.ResumeBusy = true
		drawChrome(p.screen, p.model, p.store)
		req := browserhost.ContinueRequest{BrowserID: p.view.BrowserID, InstanceEpoch: command.InstanceEpoch, PauseGeneration: command.PauseGeneration, RequestID: rand.Text(), ExpiresAt: time.Now().Add(4 * time.Minute)}
		err := p.view.ContinueChecked(ctx, req)
		if err != nil {
			query, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			outcome, queryErr := p.view.ContinuationOutcome(query, req)
			cancel()
			if queryErr == nil && outcome == "resumed" {
				err = nil
			} else if queryErr != nil || outcome != "not_consumed" {
				p.model.ResumeUnknown = true
			}
		}
		p.model.ResumeBusy = false
		if err == nil {
			p.model.Status = "Automation resumed"
			p.model.Interaction.Paused = false
			p.model.Interaction.ResumedGeneration = command.PauseGeneration
		}
		return err
	case ui.ActionKeepPaused:
		p.model.Status = "Automation remains paused"
	case ui.ActionScreenshot, ui.ActionScreenshotFull:
		full := command.Kind == ui.ActionScreenshotFull
		data, err := control.Capture(ctx, p.view.Socket, full)
		if err != nil {
			return err
		}
		_, err = screenshot.Save(screenshot.AutoPath(".local/screenshots", full), data)
		return err
	}
	return nil
}

// RunSharedPane renders one authenticated operator view. It owns neither the
// Chromium process nor another view. Ctrl+Q closes only this view.
func RunSharedPane(ctx context.Context, opts Options, view *browserhost.RemoteView) error {
	opts.normalize()
	if view == nil {
		return errors.New("shared pane requires a view")
	}
	if view.Owns() || view.LegacyOwner() {
		defer func() {
			if err := view.Close(); err != nil {
				fmt.Fprintf(opts.Stderr, "browser owner cleanup: %v\n", err)
			}
		}()
	}
	screen, err := term.Open(opts.Stdin, opts.Stdout)
	if err != nil {
		return err
	}
	defer screen.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopLease, ownerStop := view.KeepAlivePane(ctx)
	defer stopLease()
	kitty := term.QueryKittyGraphics(opts.Stdin, opts.Stdout)
	rows, cols := screen.Size()
	pixels := term.TerminalCellPixels(opts.Stdin, rows, cols)
	geom := paneGeometry(rows, cols, pixels, 0, 0)
	writer, err := render.NewImageWriter(cols, geom.ContentRows, kitty)
	if err != nil {
		return err
	}
	defer func() { _, _ = fmt.Fprint(opts.Stdout, "\x1b_Ga=d,d=A\x1b\\") }()
	p := &remotePane{view: view, sendInput: view.SendOperatorInput, screen: screen, model: ui.New(""), store: history.NewMemory()}
	if err := p.refresh(ctx); err != nil {
		if ownerAlreadyReleased(view) {
			return nil
		}
		return err
	}
	resizeViewport := func() error {
		return p.chrome(ctx, "set.viewport", map[string]int{"width": geom.ContentWidthPx, "height": geom.ContentHeightPx}, p.info.ActiveTabID)
	}
	if err := resizeViewport(); err != nil {
		return err
	}
	events := newInputQueue(64)
	pump, err := startInput(ctx, opts.Stdin, events)
	if err != nil {
		return err
	}
	defer pump.stop()
	screen.QueryPixels()
	resize := opts.Resize
	if resize == nil {
		if signals := resizeSignals(); len(signals) > 0 {
			ch := make(chan os.Signal, 1)
			signal.Notify(ch, signals...)
			defer signal.Stop(ch)
			resize = ch
		}
	}
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	type frame struct {
		png        []byte
		target     action.Target
		generation uint64
		err        error
	}
	frames := make(chan frame, 1)
	var generation uint64
	busy := false
	capture := func() {
		if busy || p.activeTarget().TargetID == "" || geom.ContentRows == 0 {
			return
		}
		busy = true
		target, revision := p.activeTarget(), generation
		go func() {
			op, stop := context.WithTimeout(ctx, 3*time.Second)
			defer stop()
			data, err := p.capture(op, target)
			select {
			case frames <- frame{data, target, revision, err}:
			case <-ctx.Done():
			}
		}()
	}
	var observationOK bool
	var pageGeometry term.Geometry
	var viewStatus string
	invalidate := func() {
		p.endDrag(ctx)
		p.shown = action.Target{}
		p.model.FocusPage()
		generation++
		viewStatus = "Waiting for current page image"
		screen.ClearBody()
	}
	observe := func() error {
		previous := p.activeTarget()
		op, stop := context.WithTimeout(ctx, 350*time.Millisecond)
		err := p.refresh(op)
		stop()
		if err != nil {
			observationOK = false
			return err
		}
		if previous != p.activeTarget() {
			invalidate()
			// Each tab starts with the host's default dimensions. Size the
			// foreground once, then map against the confirmed image dimensions.
			if p.activeTarget().TargetID != "" {
				_ = resizeViewport()
			}
		}
		op, stop = context.WithTimeout(ctx, 350*time.Millisecond)
		state, err := p.status(op)
		stop()
		observationOK = err == nil
		if err == nil {
			if state.PauseGeneration > p.model.Interaction.PauseGeneration {
				p.model.ResumeUnknown = false
			}
			p.model.Interaction = state
		}
		return nil
	}
	draw := func() {
		drawChrome(screen, p.model, p.store)
		switch {
		case p.model.Interaction.Paused:
			// Keep the generation-checked footer controls visible.
		case !observationOK:
			screen.Footer("Browser state unavailable · page input waiting")
		case p.model.Interaction.Busy && !p.model.Interaction.ReadOnly:
		case p.model.Editing:
			screen.Footer("Address editing · Enter navigate · click page or Esc to leave")
		case p.inputStatus != "":
			screen.Footer(p.inputStatus)
		case viewStatus != "" || !p.pageReady():
			if viewStatus == "" {
				viewStatus = "Waiting for current page image"
			}
			screen.Footer(viewStatus)
		case p.model.Status == "":
			screen.Footer(sharedIdleFooter)
		}
	}
	if opts.StartupPhase != nil {
		opts.StartupPhase("ready")
	}
	if err := observe(); err != nil {
		if ownerAlreadyReleased(view) {
			return nil
		}
		return err
	}
	draw()
	capture()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ownerStop:
			return nil // defers stop input/screen before releasing this owner
		case <-pump.done:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("browser pane terminal input closed")
		case <-tick.C:
			if err := observe(); err != nil {
				if ownerAlreadyReleased(view) {
					return nil
				}
				return err
			}
			draw()
			capture()
		case f := <-frames:
			busy = false
			if f.generation != generation || f.target != p.activeTarget() {
				capture()
				continue
			}
			if f.err != nil {
				if !p.pageReady() {
					viewStatus = "Page image unavailable · waiting for a fresh frame"
				}
				draw()
				continue
			}
			cfg, err := png.DecodeConfig(bytes.NewReader(f.png))
			if err != nil || cfg.Width > 8192 || cfg.Height > 8192 || int64(cfg.Width)*int64(cfg.Height) > 16_000_000 {
				viewStatus = "Invalid page image · waiting for a fresh frame"
				draw()
				continue
			}
			img, err := png.Decode(bytes.NewReader(f.png))
			if err != nil {
				viewStatus = "Invalid page image · waiting for a fresh frame"
				draw()
				continue
			}
			if err := screen.WriteBody(func(out io.Writer) error { return writer.Draw(out, img) }); err != nil {
				return err
			}
			pageGeometry = paneGeometry(rows, cols, pixels, cfg.Width, cfg.Height)
			p.shown, viewStatus = f.target, ""
			draw()
		case <-resize:
			invalidate()
			rows, cols = screen.Refresh()
			pixels = term.TerminalCellPixels(opts.Stdin, rows, cols)
			screen.QueryPixels()
			geom = paneGeometry(rows, cols, pixels, 0, 0)
			writer, err = render.NewImageWriter(cols, geom.ContentRows, kitty)
			if err != nil {
				return err
			}
			if err := resizeViewport(); err != nil {
				viewStatus = "Viewport update unavailable · waiting for page image"
			}
			draw()
			capture()
		case <-events.Ready():
			ev, ok := events.Pop()
			if !ok {
				continue
			}
			if ev.Kind == term.KeyCtrlC || ev.Kind == term.KeyCtrlQ {
				return nil
			}
			if ev.Kind == term.KeyCtrlO {
				if err := p.openExternal(ctx); err != nil {
					p.model.Status = "Open externally: " + err.Error()
				} else {
					p.model.Status = "Opened in system browser"
				}
				draw()
				continue
			}
			if command, handled := p.footerKey(ev); handled {
				if err := p.command(ctx, command); err != nil {
					p.model.Status = err.Error()
				}
				draw()
				continue
			}
			if ev.Kind == term.KeyCellPixels {
				measured := mergeCellPixels(pixels, ev.Pixels, rows, cols)
				next := paneGeometry(rows, cols, measured, 0, 0)
				pixels = measured
				if next.ContentWidthPx != geom.ContentWidthPx || next.ContentHeightPx != geom.ContentHeightPx {
					invalidate()
					geom = next
					_ = resizeViewport()
					capture()
				}
				continue
			}
			var command ui.Action
			if ev.Kind == term.KeyMouse && p.drag.TargetID != "" && (ev.Mouse.Motion || !ev.Mouse.Press) {
				p.pageMouse(ctx, pageGeometry, ev.Mouse)
			} else if ev.Kind == term.KeyMouse && (ev.Mouse.Row == rows || p.model.FooterMouseActive()) {
				if ev.Mouse.Press && !ev.Mouse.Motion && ev.Mouse.Button == 0 && ev.Mouse.Wheel == 0 && ev.Mouse.WheelX == 0 {
					p.pageFocused = false
				}
				command = p.model.HandleFooterMouse(cols, rows, ev.Mouse)
			} else if ev.Kind == term.KeyMouse && ev.Mouse.Row <= term.ChromeRows {
				command = p.model.HandleMouse(cols, ev.Mouse)
			} else if ev.Kind == term.KeyMouse {
				if observationOK {
					p.pageMouse(ctx, pageGeometry, ev.Mouse)
				}
			} else if p.model.Editing || ev.Kind == term.KeyCtrlL || ev.Kind == term.KeyCtrlR || ev.Kind == term.KeyAltLeft || ev.Kind == term.KeyAltRight {
				if ev.Kind == term.KeyCtrlL {
					p.pageFocused = false
				}
				command = p.model.Handle(ev)
			} else if in, ok := remotePageKey(ev); ok {
				if observationOK && p.pageReady() {
					p.pageInput(ctx, in, p.shown)
				}
			}
			if command.Kind == ui.ActionQuit {
				return nil
			}
			if err := p.command(ctx, command); err != nil {
				p.model.Status = err.Error()
			}
			draw()
		}
	}
}

func remotePageKey(ev term.Event) (browserhost.OperatorInput, bool) {
	if ev.Kind == term.KeyText && ev.Rune != 0 {
		return browserhost.OperatorInput{Kind: "text", Text: string(ev.Rune)}, true
	}
	keys := map[term.EventKind]string{
		term.KeyEnter: "Enter", term.KeyBackspace: "Backspace", term.KeyEscape: "Escape",
		term.KeyUp: "ArrowUp", term.KeyDown: "ArrowDown", term.KeyLeft: "ArrowLeft", term.KeyRight: "ArrowRight", term.KeyTab: "Tab",
	}
	key, ok := keys[ev.Kind]
	return browserhost.OperatorInput{Kind: "key", Key: key}, ok
}
