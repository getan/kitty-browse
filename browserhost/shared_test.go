package browserhost

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/getan/kitty-browse/internal/action"
	"github.com/getan/kitty-browse/internal/browser"
	"github.com/getan/kitty-browse/internal/host"
)

func TestSharedOperatorCapabilitiesCannotCrossViews(t *testing.T) {
	aID, bID := ViewID("gui-a", "default"), ViewID("tui-b", "default")
	a := &Host{bridge: host.NewBridge("browser-a"), socket: "a.sock", done: make(chan struct{})}
	b := &Host{bridge: host.NewBridge("browser-b"), socket: "b.sock", done: make(chan struct{})}
	s := &sharedServer{token: "master-private", records: map[string]sharedRecord{aID: {view: a, key: "operator-a"}, bID: {view: b, key: "operator-b"}}}
	for _, tc := range []struct {
		path, id, key string
		status        int
	}{
		{"/reconnect", aID, "master-private", 200},
		{"/reconnect", aID, "operator-a", 403},
		{"/open", bID, "operator-a", 403},
		{"/input", bID, "operator-a", 403},
		{"/operator-action", bID, "operator-a", 403},
		{"/input", aID, "master-private", 403},
		{"/open", aID, "", 403},
	} {
		body, _ := json.Marshal(sharedRequest{ID: tc.id})
		r := httptest.NewRequest("POST", tc.path, strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+tc.key)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s: status=%d want=%d body=%s", tc.path, w.Code, tc.status, w.Body.String())
		}
	}
	if _, err := a.OperatorAction(context.Background(), json.RawMessage(`{"action":"eval","target":{"browserId":"browser-a"},"params":{"script":"1"}}`)); err == nil {
		t.Fatal("operator chrome accepted arbitrary script")
	}
}

func TestOwnedOpenUsesIndependentLeasesAndReconnectIsBorrowed(t *testing.T) {
	dir := t.TempDir()
	id := ViewID("session", "browser")
	view := fakeSessionHost(ViewSocket(dir, id))
	view.bridge = host.NewBridge("browser-a")
	t.Cleanup(func() { _ = view.Close() })
	s := &sharedServer{token: "master", epoch: "hub-a", opts: SharedOptions{RuntimeDir: dir},
		hub: &Hub{}, records: make(map[string]sharedRecord), openView: func(_ context.Context, opts ViewOptions) (*Host, error) {
			if opts.Socket != ViewSocket(dir, id) {
				t.Fatalf("unexpected view socket %q", opts.Socket)
			}
			return view, nil
		}}
	call := func(path, key string, req sharedRequest) *httptest.ResponseRecorder {
		body, _ := json.Marshal(req)
		r := httptest.NewRequest("POST", path, strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	first := call("/open-owned", "master", sharedRequest{ID: id, OwnerLabel: "pane-a"})
	second := call("/open-owned", "master", sharedRequest{ID: id, OwnerLabel: "gui-b"})
	var a, b sharedView
	if first.Code != 200 || second.Code != 200 || json.Unmarshal(first.Body.Bytes(), &a) != nil || json.Unmarshal(second.Body.Bytes(), &b) != nil {
		t.Fatalf("open responses: %d %s / %d %s", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
	if !a.Created || b.Created || a.OwnerKey == "" || b.OwnerKey == "" || a.OwnerKey == b.OwnerKey || a.BrowserID != b.BrowserID || a.HubEpoch != "hub-a" {
		t.Fatal("opens did not receive distinct owners of the same generation")
	}
	borrowed := call("/reconnect", "master", sharedRequest{ID: id})
	var attachment sharedView
	if borrowed.Code != 200 || json.Unmarshal(borrowed.Body.Bytes(), &attachment) != nil || attachment.OwnerKey != "" {
		t.Fatal("reconnect acquired an owner capability")
	}
	if w := call("/heartbeat", attachment.OperatorKey, sharedRequest{ID: id}); w.Code != 200 || !s.records[id].seen.IsZero() {
		t.Fatal("an operator attachment renewed the view's owner lease")
	}
	if w := call("/release-owner", a.OwnerKey, sharedRequest{ID: id, BrowserID: a.BrowserID}); w.Code != 200 || !strings.Contains(w.Body.String(), `"detached"`) {
		t.Fatalf("first owner release = %d %s", w.Code, w.Body.String())
	}
	if w := call("/owner-outcome", a.OwnerKey, sharedRequest{ID: id, BrowserID: a.BrowserID, HubEpoch: a.HubEpoch}); w.Code != 200 || !strings.Contains(w.Body.String(), `"detached"`) {
		t.Fatalf("released owner receipt = %d %s", w.Code, w.Body.String())
	}
	if w := call("/release-owner", a.OwnerKey, sharedRequest{ID: id, BrowserID: a.BrowserID}); w.Code == 200 {
		t.Fatal("released owner was allowed to send a second release")
	}
	if w := call("/release-owner", b.OwnerKey, sharedRequest{ID: id, BrowserID: b.BrowserID}); w.Code != 200 || !strings.Contains(w.Body.String(), `"closing"`) {
		t.Fatalf("last owner release = %d %s", w.Code, w.Body.String())
	}
	select {
	case <-view.done:
	case <-time.After(time.Second):
		t.Fatal("last owner did not close the idle view")
	}
}

func TestViewIdentityIncludesConversationAndInstance(t *testing.T) {
	if ViewID("gui", "default") == ViewID("tui", "default") || ViewID("gui", "one") == ViewID("gui", "two") {
		t.Fatal("view identity collapsed")
	}
	for _, bad := range []string{"", "../escape", strings.Repeat("a", 25), strings.Repeat("A", 24)} {
		if validViewID(bad) {
			t.Errorf("accepted invalid view %q", bad)
		}
	}
}

func TestOperatorChromeDoesNotClearAutomationPause(t *testing.T) {
	bridge := host.NewBridge("view-a")
	bridge.Update(&browser.Tabs{}, nil)
	bridge.Pause("manual")
	view := &Host{bridge: bridge}
	raw := json.RawMessage(`{"id":"new","action":"tab.new","params":{"url":"about:blank"},"target":{"browserId":"view-a"}}`)
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	response, err := bridge.Execute(ctx, raw)
	if err != nil || !strings.Contains(string(response), "browser_paused") {
		t.Fatalf("automation was not stopped: %s %v", response, err)
	}
	go func() {
		select {
		case call := <-bridge.Calls:
			call.Reply <- action.Response{ID: call.Req.ID, OK: true, Result: json.RawMessage(`{}`)}
		case <-ctx.Done():
		}
	}()
	response, err = view.OperatorAction(ctx, raw)
	if err != nil || !strings.Contains(string(response), `"ok":true`) {
		t.Fatalf("authenticated operator chrome did not work: %s %v", response, err)
	}
	if !bridge.Interaction().Paused {
		t.Fatal("manual browser chrome implicitly resumed automation")
	}
	response, err = bridge.Execute(ctx, raw)
	if err != nil || !strings.Contains(string(response), "browser_paused") {
		t.Fatalf("operator action bypassed the later automation gate: %s %v", response, err)
	}
}

func TestExpiredFrontendReleasesOnlyItsView(t *testing.T) {
	a, b := fakeSessionHost("a.sock"), fakeSessionHost("b.sock")
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	now := time.Now()
	s := &sharedServer{records: map[string]sharedRecord{
		"a": {view: a, key: "a", seen: now.Add(-3 * time.Minute)},
		"b": {view: b, key: "b", seen: now},
	}}
	s.expireViews(now)
	select {
	case <-a.done:
	case <-time.After(time.Second):
		t.Fatal("crashed frontend's view stayed alive")
	}
	select {
	case <-b.done:
		t.Fatal("expired lease closed another frontend's view")
	default:
	}
	if !s.records["a"].seen.IsZero() {
		t.Fatal("expired view retained its legacy lease")
	}
}

func TestOwnerLeaseReleaseIsScopedAndPreservesPausedView(t *testing.T) {
	id := ViewID("session", "browser")
	view := fakeSessionHost("browser-a")
	t.Cleanup(func() { _ = view.Close() })
	s := &sharedServer{token: "master", records: map[string]sharedRecord{
		id: {view: view, key: "operator", owners: map[string]sharedOwner{"owner-a": {seen: time.Now(), label: "a"}, "owner-b": {seen: time.Now(), label: "b"}}},
	}}
	request := func(key string) (int, string) {
		body, _ := json.Marshal(sharedRequest{ID: id, BrowserID: "browser-a"})
		r := httptest.NewRequest("POST", "/release-owner", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if status, body := request("operator"); status != 403 {
		t.Fatalf("borrowed operator released owner: %d %s", status, body)
	}
	if status, body := request("owner-a"); status != 200 || !strings.Contains(body, `"detached"`) {
		t.Fatalf("first release: %d %s", status, body)
	}
	select {
	case <-view.done:
		t.Fatal("first owner closed another owner's view")
	default:
	}
	view.bridge.Pause("manual")
	if status, body := request("owner-b"); status != 200 || !strings.Contains(body, `"protected"`) {
		t.Fatalf("paused release: %d %s", status, body)
	}
	s.expireViews(time.Now().Add(10 * time.Minute))
	select {
	case <-view.done:
		t.Fatal("automatic cleanup closed a protected view")
	default:
	}
	if !s.records[id].protected {
		t.Fatal("ownerless paused view was not protected")
	}
}

func TestOwnerReleaseClosesOnlyExactIdleView(t *testing.T) {
	id := ViewID("session", "browser")
	a, b := fakeSessionHost("browser-a"), fakeSessionHost("browser-b")
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	s := &sharedServer{records: map[string]sharedRecord{
		id:                         {view: a, key: "operator", owners: map[string]sharedOwner{"owner": {seen: time.Now(), label: "a"}}},
		ViewID("other", "browser"): {view: b, key: "other", owners: map[string]sharedOwner{"other-owner": {seen: time.Now(), label: "b"}}},
	}}
	call := func(browserID string) (int, string) {
		body, _ := json.Marshal(sharedRequest{ID: id, BrowserID: browserID})
		r := httptest.NewRequest("POST", "/release-owner", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer owner")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if status, _ := call("replaced"); status != 403 {
		t.Fatal("accepted a changed browser identity")
	}
	if status, body := call("browser-a"); status != 200 || !strings.Contains(body, `"closing"`) {
		t.Fatalf("release = %d %s", status, body)
	}
	select {
	case <-a.done:
	case <-time.After(time.Second):
		t.Fatal("released view did not stop")
	}
	select {
	case <-b.done:
		t.Fatal("release stopped an unrelated view")
	default:
	}
}

func TestTrustedOwnerReleaseChecksEpochLabelAndCoowners(t *testing.T) {
	id := ViewID("session", "pane")
	view := fakeSessionHost("browser-a")
	t.Cleanup(func() { _ = view.Close() })
	s := &sharedServer{token: "master", epoch: "hub-a", records: map[string]sharedRecord{
		id: {view: view, key: "operator", owners: map[string]sharedOwner{
			"owner-a": {seen: time.Now(), label: "pane-a"},
			"owner-b": {seen: time.Now(), label: "gui-b"},
		}},
	}}
	call := func(key, epoch, label string, single bool) (int, string) {
		body, _ := json.Marshal(sharedRequest{ID: id, BrowserID: "browser-a", HubEpoch: epoch, OwnerLabel: label, RequireSingle: single})
		r := httptest.NewRequest("POST", "/release-owner-by-label", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if status, _ := call("operator", "hub-a", "pane-a", true); status != 403 {
		t.Fatal("operator attachment was allowed to release a pane owner")
	}
	if status, _ := call("master", "old-hub", "pane-a", true); status != 403 {
		t.Fatal("stale hub epoch was accepted")
	}
	if status, body := call("master", "hub-a", "pane-a", true); status != 200 || !strings.Contains(body, `"shared"`) {
		t.Fatalf("co-owned view was not protected: %d %s", status, body)
	}
	if len(s.records[id].owners) != 2 {
		t.Fatal("refused release altered owner set")
	}
	if status, body := call("master", "hub-a", "pane-a", false); status != 200 || !strings.Contains(body, `"detached"`) {
		t.Fatalf("absent pane owner was not detached: %d %s", status, body)
	}
	if len(s.records[id].owners) != 1 {
		t.Fatal("detaching the missing pane affected another owner")
	}
}

func TestRunningPausedPaneKeepsItsOwnerLease(t *testing.T) {
	id := ViewID("session", "pane")
	view := fakeSessionHost("browser-a")
	t.Cleanup(func() { _ = view.Close() })
	view.bridge.Pause("manual")
	s := &sharedServer{token: "master", epoch: "hub-a", records: map[string]sharedRecord{
		id: {view: view, key: "operator", owners: map[string]sharedOwner{"owner": {seen: time.Now(), label: "pane-a"}}},
	}}
	body, _ := json.Marshal(sharedRequest{ID: id, BrowserID: "browser-a", HubEpoch: "hub-a", OwnerLabel: "pane-a", RequireSingle: true})
	r := httptest.NewRequest("POST", "/release-owner-by-label", strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer master")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"protected"`) || len(s.records[id].owners) != 1 {
		t.Fatalf("paused pane lost its owner: %d %s", w.Code, w.Body.String())
	}
	select {
	case <-view.done:
		t.Fatal("paused pane's browser was closed")
	default:
	}
}

func TestPaneStopDetachesOnlyRequestedOwnerAndFencesTakeover(t *testing.T) {
	id := ViewID("session", "pane")
	view := fakeSessionHost("browser-a")
	t.Cleanup(func() { _ = view.Close() })
	s := &sharedServer{token: "master", epoch: "hub-a", records: map[string]sharedRecord{
		id: {view: view, key: "operator", owners: map[string]sharedOwner{
			"pane-key": {seen: time.Now(), label: "pane"},
			"gui-key":  {seen: time.Now(), label: "gui"},
		}},
	}}
	call := func(path, key string, req sharedRequest) *httptest.ResponseRecorder {
		body, _ := json.Marshal(req)
		r := httptest.NewRequest("POST", path, strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	stop := sharedRequest{ID: id, BrowserID: "browser-a", HubEpoch: "hub-a", OwnerLabel: "pane", StopUntilMS: time.Now().Add(5 * time.Second).UnixMilli()}
	if w := call("/request-pane-stop", "master", stop); w.Code != 200 || !strings.Contains(w.Body.String(), `"requested"`) {
		t.Fatalf("pane stop = %d %s", w.Code, w.Body.String())
	}
	view.bridge.Pause("manual")
	if state := view.bridge.Interaction(); state.Paused || !state.Busy {
		t.Fatalf("takeover was not fenced while pane exits: %+v", state)
	}
	if w := call("/owner-heartbeat", "pane-key", sharedRequest{ID: id, BrowserID: "browser-a"}); w.Code != 200 || !strings.Contains(w.Body.String(), `"stopRequested":true`) {
		t.Fatalf("owner heartbeat = %d %s", w.Code, w.Body.String())
	}
	if w := call("/release-owner", "pane-key", sharedRequest{ID: id, BrowserID: "browser-a"}); w.Code != 200 || !strings.Contains(w.Body.String(), `"detached"`) {
		t.Fatalf("pane release = %d %s", w.Code, w.Body.String())
	}
	select {
	case <-view.done:
		t.Fatal("detaching the pane closed the GUI's view")
	default:
	}
	if !view.bridge.Interaction().Busy {
		t.Fatal("reservation ended before pane exit was acknowledged")
	}
	if w := call("/ack-pane-stop", "master", stop); w.Code != 200 || !strings.Contains(w.Body.String(), `"acknowledged"`) {
		t.Fatalf("pane exit acknowledgment = %d %s", w.Code, w.Body.String())
	}
	if view.bridge.Interaction().Busy || len(s.records[id].owners) != 1 {
		t.Fatal("pane exit did not restore the other owner's view")
	}
}

func TestDeliveredPaneStopTimeoutProtectsView(t *testing.T) {
	view := fakeSessionHost("browser-a")
	t.Cleanup(func() { _ = view.Close() })
	if got := view.reservePaneDetach(); got != "reserved" {
		t.Fatal(got)
	}
	id := ViewID("session", "pane")
	now := time.Now()
	s := &sharedServer{records: map[string]sharedRecord{
		id: {view: view, key: "operator", owners: map[string]sharedOwner{"pane": {seen: now, label: "pane"}},
			stop: &paneStop{label: "pane", deadline: now, delivered: true}},
	}}
	s.expireViews(now.Add(time.Second))
	state := view.bridge.Interaction()
	if !state.Paused || state.Busy || !s.records[id].protected {
		t.Fatalf("ambiguous pane stop was not protected: %+v", state)
	}
}
