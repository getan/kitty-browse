package browser

import (
	"context"
	"encoding/json"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

// clipboardQueue is the page-side array the hook appends to. The pane drains it
// on its own tick; nothing here depends on CDP delivering an event.
const clipboardQueue = "__kittyBrowseClipboardQueue"

// clipboardHook runs in every document before the page's own scripts. It gives
// the page the two clipboard calls it expects, and queues both.
//
// A browser pane is headless Chromium drawn into a terminal: navigator.clipboard
// and the deprecated document.execCommand("copy") reach a renderer that has no
// window to hand text to, so a site's own copy button silently did nothing.
// Overriding them here is what makes that button work.
//
// The queue is a plain array rather than a CDP binding: a binding fires and its
// notification never reached this process, which is the failure that made the
// first attempt look installed and still copy nothing. An array the pane reads
// cannot be missed that way.
//
// Reads are untouched (a page still cannot see the clipboard), and a failure
// inside the override never throws into page code, so a site sees a resolved
// promise exactly as it did on a browser whose clipboard worked.
const clipboardHook = `(function(){
  if (window.__kittyBrowseClipboardHook) { return }
  window.__kittyBrowseClipboardHook = true;
  if (!window.` + clipboardQueue + `) { window.` + clipboardQueue + ` = [] }
  var send = function(text){
    try {
      var s = String(text == null ? "" : text);
      if (s) { window.` + clipboardQueue + `.push(s) }
    } catch (e) {}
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

// drainClipboardJS returns the queued copies and clears the queue in one step, so
// a copy is delivered once even if two drains overlap.
const drainClipboardJS = `(function(){
  var q = window.` + clipboardQueue + `;
  if (!q || !q.length) { return "[]" }
  window.` + clipboardQueue + ` = [];
  return JSON.stringify(q);
})()`

// SetClipboardSink receives the text a page asked to copy.
func (s *Session) SetClipboardSink(fn func(string)) {
	if s == nil {
		return
	}
	s.clipboardSink = fn
}

// installClipboardHook registers the document hook on an already started target.
// It runs before the first navigation, so the hook is present in the document
// the person opens.
func (s *Session) installClipboardHook() error {
	if s == nil || s.ctx == nil {
		return nil
	}
	return chromedp.Do(s.ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, page.AddScriptToEvaluateOnNewDocument,
			page.AddScriptToEvaluateOnNewDocumentParams{Source: clipboardHook})
		return err
	}))
}

// DrainClipboard delivers every copy the page queued since the last drain.
// It is called from the pane's tick, so a copy costs no extra goroutine and
// nothing depends on an event arriving.
//
// The evaluation runs on the session's own chromedp context. A caller's plain
// context is not one chromedp can drive, and passing one made the drain fail
// while the queue on the page sat full: the copy worked and nothing arrived.
// The error is returned rather than swallowed so that failure cannot be silent
// a second time.
func (s *Session) DrainClipboard() error {
	if s == nil || s.clipboardSink == nil {
		return nil
	}
	raw, err := chromedp.Run(s.ctx, chromedp.Evaluate[string](drainClipboardJS))
	if err != nil {
		return err
	}
	var texts []string
	if err := json.Unmarshal([]byte(raw), &texts); err != nil {
		return err
	}
	for _, text := range texts {
		if text != "" {
			s.clipboardSink(text)
		}
	}
	return nil
}
