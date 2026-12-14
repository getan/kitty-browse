package browser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// TestClipboardHookDeliversPageCopy drives a real headless page: the page's own
// click handler calls navigator.clipboard.writeText, and the drain must deliver
// that text. The unit tests only prove the hook string carries the overrides;
// this proves they run and reach the sink.
func TestClipboardHookDeliversPageCopy(t *testing.T) {
	if testing.Short() {
		t.Skip("needs Chromium")
	}
	page := `<!doctype html><button id="b">copy</button><script>
document.getElementById('b').addEventListener('click', function(){
  navigator.clipboard.writeText('from-the-page');
});
</script>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	s, err := Open(ctx, srv.URL, 30*time.Second)
	if err != nil {
		t.Skipf("no Chromium available: %v", err)
	}
	defer s.Close()

	got := make(chan string, 4)
	s.SetClipboardSink(func(text string) { got <- text })

	// The page's own handler runs, the way a click runs it; evaluate only stands
	// in for the pointer.
	if _, err := chromedp.Run(s.Context(), chromedp.Evaluate[any](`document.getElementById('b').click() || true`)); err != nil {
		t.Fatalf("click: %v", err)
	}
	// The pane drains on its tick; the test drains directly for the same reason.
	if err := s.DrainClipboard(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	select {
	case text := <-got:
		if text != "from-the-page" {
			t.Fatalf("clipboard text = %q, want from-the-page", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the page's copy never reached the sink")
	}
}
