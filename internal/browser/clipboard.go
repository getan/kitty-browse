package browser

import (
	"context"
	"encoding/json"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

// clipboardBinding is the page-side function the injected hook calls. The name
// is unlikely to collide with a page's own globals.
const clipboardBinding = "__kittyBrowseClipboard"

// clipboardHook runs in every document before the page's own scripts. It gives
// the page the two clipboard calls it expects, and routes both to the binding.
//
// A browser pane is headless Chromium drawn into a terminal: navigator.clipboard
// and the deprecated document.execCommand("copy") reach a renderer that has no
// window to hand text to, so a site's own copy button silently did nothing.
// Overriding them here is what makes that button work: every write is forwarded
// to the terminal instead of being dropped.
//
// The override is deliberately narrow. Reads are untouched (a page still cannot
// see the clipboard), and a failure to parse our own payload never throws into
// page code, so a site sees a resolved promise exactly as it did on a browser
// whose clipboard worked.
const clipboardHook = `(function(){
  if (window.__kittyBrowseClipboardHook) { return }
  window.__kittyBrowseClipboardHook = true;
  var send = function(text){
    try { window.` + clipboardBinding + `(String(text == null ? "" : text)) } catch (e) {}
    return Promise.resolve();
  };
  try {
    if (navigator.clipboard) {
      navigator.clipboard.writeText = function(t){ return send(t) };
      if (navigator.clipboard.write) {
        navigator.clipboard.write = function(items){
          try {
            for (var i = 0; i < items.length; i++) {
              items[i].getType("text/plain").then(function(b){ b.text().then(send) });
            }
          } catch (e) {}
          return Promise.resolve();
        };
      }
    }
  } catch (e) {}
  try {
    var exec = document.execCommand.bind(document);
    document.execCommand = function(cmd){
      if (String(cmd).toLowerCase() === "copy") {
        var sel = window.getSelection ? String(window.getSelection()) : "";
        if (!sel) {
          var el = document.activeElement;
          if (el && (el.tagName === "INPUT" || el.tagName === "TEXTAREA")) {
            sel = el.value.substring(el.selectionStart, el.selectionEnd);
          }
        }
        send(sel);
        return true;
      }
      return exec.apply(null, arguments);
    };
  } catch (e) {}
})();`

// clipboardSink receives the text a page asked to copy. It is one per session
// and is called from the CDP event goroutine.
func (s *Session) SetClipboardSink(fn func(string)) {
	if s == nil {
		return
	}
	s.clipboardSink.Store(&fn)
}

// installClipboardHook registers the binding and the document hook on an already
// started target. It runs before the first navigation, so the hook is present in
// the document the user opens.
func (s *Session) installClipboardHook() error {
	if s == nil || s.ctx == nil {
		return nil
	}
	return chromedp.Do(s.ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		// The binding survives reloads and reaches contexts created later.
		if _, err := cdp.Call(ctx, t, runtime.AddBinding, runtime.AddBindingParams{Name: clipboardBinding}); err != nil {
			return err
		}
		if _, err := cdp.Call(ctx, t, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: clipboardHook}); err != nil {
			return err
		}
		go s.watchClipboard(ctx, t)
		return nil
	}))
}

// watchClipboard delivers binding calls to the sink for the life of the target.
func (s *Session) watchClipboard(ctx context.Context, t cdp.Session) {
	for e, err := range cdp.Events(ctx, t, runtime.BindingCalled) {
		if err != nil {
			return
		}
		if e.Name != clipboardBinding {
			continue
		}
		var text string
		// The binding takes one string argument; a page that sends something
		// else gets no copy rather than a guessed one.
		if json.Unmarshal([]byte(e.Payload), &text) != nil {
			continue
		}
		if sink := s.clipboardSink.Load(); sink != nil {
			(*sink)(text)
		}
	}
}
