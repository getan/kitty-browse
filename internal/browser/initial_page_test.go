package browser

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

func TestInitialDOMDoesNotWaitForLoad(t *testing.T) {
	nav := page.NavigateResult{FrameID: "main", LoaderID: "new"}
	events := func(yield func(page.EventLifecycleEvent, error) bool) {
		for _, ev := range []page.EventLifecycleEvent{
			{FrameID: "main", LoaderID: "blank", Name: "load"},
			{FrameID: "child", LoaderID: "new", Name: "DOMContentLoaded"},
			{FrameID: "main", LoaderID: "new", Name: "init"},
		} {
			if !yield(ev, nil) {
				t.Fatalf("accepted unrelated event: %+v", ev)
			}
		}
		if yield(page.EventLifecycleEvent{FrameID: "main", LoaderID: "new", Name: "DOMContentLoaded"}, nil) {
			t.Fatal("still waiting for subresources after the main DOM was ready")
		}
	}
	if err := waitInitialDOM(t.Context(), nav, events); err != nil {
		t.Fatal(err)
	}
}

func TestInitialDOMFollowsMainFrameReplacement(t *testing.T) {
	nav := page.NavigateResult{FrameID: "main", LoaderID: "first"}
	events := func(yield func(page.EventLifecycleEvent, error) bool) {
		for _, ev := range []page.EventLifecycleEvent{
			{FrameID: "main", LoaderID: "blank", Name: "init"},
			{FrameID: "main", LoaderID: "blank", Name: "DOMContentLoaded"},
			{FrameID: "main", LoaderID: "first", Name: "init"},
			{FrameID: "main", LoaderID: "second", Name: "init"},
			{FrameID: "child", LoaderID: "iframe", Name: "init"},
			{FrameID: "main", LoaderID: "first", Name: "load"},
		} {
			if !yield(ev, nil) {
				t.Fatalf("premature readiness: %+v", ev)
			}
		}
		yield(page.EventLifecycleEvent{FrameID: "main", LoaderID: "second", Name: "DOMContentLoaded"}, nil)
	}
	if err := waitInitialDOM(t.Context(), nav, events); err != nil {
		t.Fatal(err)
	}
}

func TestInitialDOMIncompleteNavigation(t *testing.T) {
	nav := page.NavigateResult{FrameID: "main", LoaderID: "new"}
	closed := func(func(page.EventLifecycleEvent, error) bool) {}
	if err := waitInitialDOM(t.Context(), nav, closed); err == nil {
		t.Fatal("closed stream reported ready")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := waitInitialDOM(ctx, nav, closed); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	failed := func(yield func(page.EventLifecycleEvent, error) bool) {
		yield(page.EventLifecycleEvent{}, context.DeadlineExceeded)
	}
	if err := waitInitialDOM(t.Context(), nav, failed); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
	for _, result := range []page.NavigateResult{{}, {FrameID: "main"}, {IsDownload: true}} {
		if err := waitInitialDOM(t.Context(), result, nil); err == nil {
			t.Fatalf("unexpected document: %+v", result)
		}
	}
	nav.ErrorText = "net::ERR_CONNECTION_REFUSED"
	var loadErr *chromedp.LoadError
	if err := waitInitialDOM(t.Context(), nav, nil); !errors.As(err, &loadErr) || loadErr.ErrorText != nav.ErrorText {
		t.Fatalf("navigation error lost: %v", err)
	}
}

// Hold an image until the redirected page is usable. A full-load wait would
// deadlock until the safety timeout, rather than just being measurably slower.
func TestInitialDOMRedirectWithPendingImageIntegration(t *testing.T) {
	chrome := launchIntegrationChrome(t)
	release := make(chan struct{})
	requested := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "/page", http.StatusFound)
		case "/page":
			fmt.Fprint(w, `<!doctype html><title>redirected</title><body>Visible<img src="/image">`)
		case "/image":
			select {
			case requested <- struct{}{}:
			default:
			}
			select {
			case <-release:
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
				t.Error("page open waited for the image")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer close(release)
	tabs, _ := launchIntegrationTabs(t, LaunchOptions{ExecutablePath: chrome, Private: true, RequireSandbox: true}, server.URL)
	s := tabs.Active()
	if s.LoadError() != nil || s.URL() != server.URL+"/page" {
		t.Fatalf("wrong initial page: %s (%v)", s.URL(), s.LoadError())
	}
	select {
	case <-requested:
	case <-time.After(3 * time.Second):
		t.Fatal("image was not requested")
	}
	text, err := chromedp.Run(s.Context(), chromedp.Evaluate[string](`document.body.textContent`))
	if err != nil || text != "Visible" {
		t.Fatalf("initial body: %q, %v", text, err)
	}
}
