package browser

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

// Start rendering the first page without waiting for images and subframes.
// Subsequent navigations retain the normal full-load contract. Only the wait
// ends here: the tab's lifetime and pending network requests are unaffected.
func (s *Session) loadInitialPage(operation context.Context, url string, timeout time.Duration) error {
	navigate := chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		// chromedp enables lifecycle events when it attaches the target. Subscribe
		// before navigating so even events preceding the CDP reply are buffered.
		events := chromedp.Events(ctx, page.LifecycleEvent)
		nav, err := cdp.Call(ctx, t, page.Navigate, page.NavigateParams{URL: url})
		if err != nil {
			return err
		}
		return waitInitialDOM(ctx, nav, events)
	})
	if err := s.run(operation, timeout, navigate, chromedp.WaitReady("body")); err != nil {
		return fmt.Errorf("load %s: %w", url, err)
	}
	return nil
}

func waitInitialDOM(ctx context.Context, nav page.NavigateResult, events iter.Seq2[page.EventLifecycleEvent, error]) error {
	if nav.ErrorText != "" {
		return &chromedp.LoadError{ErrorText: nav.ErrorText}
	}
	if nav.IsDownload || nav.FrameID == "" || nav.LoaderID == "" {
		return errors.New("initial navigation did not identify a new document")
	}
	loader := nav.LoaderID
	started := false
	for event, err := range events {
		if err != nil {
			return err
		}
		if event.FrameID != nav.FrameID || event.LoaderID == "" {
			continue
		}
		// A script can replace the document before DOMContentLoaded. Follow
		// subsequent main-frame commits only after seeing our own loader, so
		// queued events from the initial about:blank cannot take its place.
		if started && event.Name == "init" {
			loader = event.LoaderID
		}
		if event.LoaderID != loader {
			continue
		}
		started = true
		if event.Name == "DOMContentLoaded" || event.Name == "load" {
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("target closed before the initial document was ready")
}
