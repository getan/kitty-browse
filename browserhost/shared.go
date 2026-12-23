package browserhost

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/getan/kitty-browse/internal/transport"
)

const SharedProtocol = "kitty-browse-views-v1"

// SharedOptions is supplied only by the trusted embedder, never a page or model.
// StateDir holds an owner-only credential outside the agent's file boundary;
// RuntimeDir holds short Unix sockets. One server owns a dedicated profile.
type SharedOptions struct {
	Browser              Options
	StateDir, RuntimeDir string
	IdleTimeout          time.Duration
}

// ViewID binds a conversation and an optional independently opened instance.
func ViewID(conversation, instance string) string {
	sum := sha256.Sum256([]byte(conversation + "\x00" + instance))
	return hex.EncodeToString(sum[:12])
}

type sharedView struct {
	ID          string `json:"id"`
	Socket      string `json:"socket"`
	BrowserID   string `json:"browserId"`
	OperatorKey string `json:"operatorKey"`
	OwnerKey    string `json:"ownerKey,omitempty"`
	OwnerLabel  string `json:"ownerLabel,omitempty"`
	Created     bool   `json:"created,omitempty"`
	HubEpoch    string `json:"hubEpoch,omitempty"`
}

// RemoteView is a trusted operator connection. Do not expose its credential to
// tools, logs or transcripts. The ordinary Socket serves automation only.
type RemoteView struct {
	Socket, BrowserID, HubEpoch, OwnerLabel string
	id, key, hub                            string
	ownerKey                                string
	created                                 bool
	legacyOwner                             bool
	releaseMu                               sync.Mutex
	releaseDispatched                       bool
}

type sharedRequest struct {
	ID            string           `json:"id"`
	URL           string           `json:"url,omitempty"`
	ProxyServer   string           `json:"proxyServer,omitempty"`
	Input         *OperatorInput   `json:"input,omitempty"`
	Action        json.RawMessage  `json:"action,omitempty"`
	Continuation  *ContinueRequest `json:"continuation,omitempty"`
	Challenge     string           `json:"challenge,omitempty"`
	BrowserID     string           `json:"browserId,omitempty"`
	HubEpoch      string           `json:"hubEpoch,omitempty"`
	OwnerLabel    string           `json:"ownerLabel,omitempty"`
	RequireSingle bool             `json:"requireSingle,omitempty"`
	StopUntilMS   int64            `json:"stopUntilMs,omitempty"`
	Owned         bool             `json:"owned,omitempty"`
}

type sharedOwner struct {
	seen  time.Time
	label string
}

type sharedRecord struct {
	view      *Host
	key       string
	seen      time.Time // legacy owner heartbeat; zero for owner-lease-only views
	owners    map[string]sharedOwner
	protected bool
	stop      *paneStop
}

type paneStop struct {
	label     string
	deadline  time.Time
	delivered bool
	released  bool
}

type ownerReceipt struct {
	viewID    string
	browserID string
	state     string
	at        time.Time
}

type sharedServer struct {
	mu       sync.Mutex
	launchMu sync.Mutex
	opts     SharedOptions
	token    string
	epoch    string
	hub      *Hub
	records  map[string]sharedRecord
	receipts map[string]ownerReceipt
	pending  int
	closing  bool
	last     time.Time
	start    func(context.Context, Options) (*Hub, error)
	openView func(context.Context, ViewOptions) (*Host, error)
}

// ServeShared runs a single profile owner. Its advisory runtime lock prevents
// concurrent starts; normal shutdown flushes the profile after closing views.
func ServeShared(ctx context.Context, opts SharedOptions) error {
	if !filepath.IsAbs(opts.StateDir) || !filepath.IsAbs(opts.RuntimeDir) || opts.Browser.Private || !filepath.IsAbs(opts.Browser.ProfileDir) {
		return errors.New("shared browser requires dedicated absolute state/runtime paths and a persistent profile")
	}
	for _, dir := range []string{opts.StateDir, opts.RuntimeDir} {
		if err := secureSharedDir(dir); err != nil {
			return err
		}
	}
	lock, err := transport.Lock(filepath.Join(opts.RuntimeDir, "hub.lock"))
	if err != nil {
		return err
	}
	defer lock()
	socket := SharedSocket(opts.RuntimeDir)
	if err := ensureEndpointAvailable(ctx, socket); err != nil {
		switch {
		case errors.Is(err, errEndpointLive):
			return errors.New("shared browser already running")
		case errors.Is(err, errEndpointNotSocket):
			return errors.New("shared endpoint is not a socket")
		default:
			return err
		}
	}
	token := rand.Text() + rand.Text()
	if err := writeSharedToken(filepath.Join(opts.StateDir, "hub.auth"), token); err != nil {
		return err
	}
	listener, cleanup, err := transport.Listen(socket)
	if err != nil {
		return err
	}
	defer func() {
		_ = listener.Close()
		_ = cleanup()
	}()
	lifetime, stopLifetime := context.WithCancel(ctx)
	defer stopLifetime()
	s := &sharedServer{opts: opts, token: token, epoch: rand.Text(), records: make(map[string]sharedRecord), last: time.Now()}
	s.start = func(start context.Context, options Options) (*Hub, error) { return startHub(start, lifetime, options) }
	server := &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 8192}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer func() {
		stopLifetime()
		_ = server.Close()
		s.launchMu.Lock()
		defer s.launchMu.Unlock()
		if s.hub != nil {
			_ = s.hub.Close()
		}
	}()
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = 30 * time.Second
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return err
		case <-tick.C:
			s.expireViews(time.Now())
			s.mu.Lock()
			idle := s.pending == 0 && len(s.records) == 0 && time.Since(s.last) >= opts.IdleTimeout
			if idle {
				s.closing = true
			}
			s.mu.Unlock()
			if idle {
				return nil
			}
		}
	}
}

func secureSharedDir(dir string) error {
	for p := filepath.Clean(dir); p != filepath.Dir(p); p = filepath.Dir(p) {
		if st, err := os.Lstat(p); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("shared state traverses symlink: %s", p)
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || !transport.Owned(dir) {
		return errors.New("shared directory is not owned by this user")
	}
	return os.Chmod(dir, 0700)
}

func writeSharedToken(path, token string) error {
	if st, err := os.Lstat(path); err == nil && (!st.Mode().IsRegular() || !transport.Owned(path)) {
		return errors.New("invalid shared credential file")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".auth-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(token); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := prepareReplace(path); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func validViewID(id string) bool {
	if len(id) != 24 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && strings.ToLower(id) == id
}

func (s *sharedServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/health" {
		_ = json.NewEncoder(w).Encode(map[string]string{"protocol": SharedProtocol})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "unsupported method", 405)
		return
	}
	var req sharedRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		http.Error(w, "invalid request", 400)
		return
	}
	var extra any
	if d.Decode(&extra) != io.EOF || !validViewID(req.ID) {
		http.Error(w, "invalid request", 400)
		return
	}
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	record, found := s.records[req.ID]
	master := s.token != "" && subtle.ConstantTimeCompare([]byte(key), []byte(s.token)) == 1
	operator := found && record.key != "" && subtle.ConstantTimeCompare([]byte(key), []byte(record.key)) == 1
	_, owner := record.owners[key]
	owner = found && key != "" && owner
	receipt, released := s.receipts[key]
	released = key != "" && released && receipt.viewID == req.ID && receipt.browserID == req.BrowserID && time.Since(receipt.at) < 10*time.Minute
	if !master && !operator && !owner && !released {
		s.mu.Unlock()
		http.Error(w, "unauthorized", 403)
		return
	}
	if s.closing {
		s.mu.Unlock()
		http.Error(w, "shared browser is shutting down; inspect before reopening", 409)
		return
	}
	s.pending++
	s.last = time.Now()
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.pending--; s.last = time.Now(); s.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	switch r.URL.Path {
	case "/open", "/open-owned", "/reconnect":
		if !master {
			http.Error(w, "unauthorized", 403)
			return
		}
		if r.URL.Path == "/reconnect" {
			if !found {
				http.Error(w, "view unavailable", 404)
				return
			}
			_ = json.NewEncoder(w).Encode(sharedView{ID: req.ID, Socket: record.view.Socket(), BrowserID: record.view.bridge.ID, OperatorKey: record.key, HubEpoch: s.epoch})
			return
		}
		req.Owned = r.URL.Path == "/open-owned"
		view, err := s.open(ctx, req)
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		_ = json.NewEncoder(w).Encode(view)
	case "/input":
		if !operator || req.Input == nil {
			http.Error(w, "operator connection required", 403)
			return
		}
		if err := record.view.SendOperatorInput(ctx, *req.Input); err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	case "/operator-action":
		if !operator {
			http.Error(w, "operator connection required", 403)
			return
		}
		raw, err := record.view.OperatorAction(ctx, req.Action)
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		_, _ = w.Write(raw)
	case "/continue", "/continuation-outcome", "/attest":
		if !operator {
			http.Error(w, "operator connection required", 403)
			return
		}
		if r.URL.Path == "/attest" {
			if len(req.Challenge) < 16 || len(req.Challenge) > 128 {
				http.Error(w, "attestation challenge required", 400)
				return
			}
			mode := "direct"
			if s.opts.Browser.ProxyServer != "" {
				mode = "proxy"
			}
			_ = json.NewEncoder(w).Encode(ViewAttestation{ViewID: req.ID, BrowserID: record.view.bridge.ID, InstanceEpoch: record.view.bridge.ID, Socket: record.view.Socket(), LoginProfile: s.opts.Browser.LoginProfile, ProxyMode: mode, ChromiumSandbox: s.opts.Browser.RequireSandbox, Challenge: req.Challenge, RuntimeEnvelope: "browser_runtime", RuntimePolicyDigest: RuntimePolicyDigest(s.opts.Browser)})
			return
		}
		if req.Continuation == nil {
			http.Error(w, "continuation required", 400)
			return
		}
		if r.URL.Path == "/continuation-outcome" {
			_ = json.NewEncoder(w).Encode(map[string]string{"outcome": record.view.bridge.ContinuationOutcome(*req.Continuation)})
			return
		}
		if err := record.view.ContinueChecked(ctx, *req.Continuation); err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		_ = json.NewEncoder(w).Encode(record.view.bridge.Interaction())
	case "/heartbeat", "/owner-heartbeat":
		if r.URL.Path == "/owner-heartbeat" {
			if !owner || req.BrowserID != record.view.bridge.ID {
				http.Error(w, "owner lease or browser identity changed", 403)
				return
			}
			s.mu.Lock()
			updated := false
			stopRequested := false
			if current, ok := s.records[req.ID]; ok && current.view == record.view {
				if lease, exists := current.owners[key]; exists {
					lease.seen = time.Now()
					current.owners[key] = lease
					if current.stop != nil && !current.stop.released && current.stop.label == lease.label && time.Now().Before(current.stop.deadline) {
						current.stop.delivered = true
						stopRequested = true
					}
					updated = true
				}
			}
			s.mu.Unlock()
			if !updated {
				http.Error(w, "owner lease was released", 409)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"stopRequested": stopRequested})
			return
		}
		if !operator {
			http.Error(w, "operator connection required", 403)
			return
		}
		s.mu.Lock()
		if current, ok := s.records[req.ID]; ok && current.view == record.view {
			// An observer of an owner-lease-only view cannot keep it alive with
			// the shared operator key. Legacy owners retain their old heartbeat.
			if !current.seen.IsZero() {
				current.seen = time.Now()
				s.records[req.ID] = current
			}
		}
		s.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	case "/release-owner", "/release-owner-by-label":
		byLabel := r.URL.Path == "/release-owner-by-label"
		if byLabel && (!master || req.OwnerLabel == "" || req.HubEpoch == "" || req.HubEpoch != s.epoch) {
			http.Error(w, "trusted owner identity required", 403)
			return
		}
		if !byLabel && !owner || !found || req.BrowserID != record.view.bridge.ID {
			http.Error(w, "owner lease or browser identity changed", 403)
			return
		}
		s.mu.Lock()
		current, ok := s.records[req.ID]
		if !ok || current.view != record.view {
			s.mu.Unlock()
			http.Error(w, "view changed", 409)
			return
		}
		ownerKey := key
		if byLabel {
			ownerKey = ""
			for candidate, lease := range current.owners {
				if lease.label == req.OwnerLabel {
					if ownerKey != "" {
						s.mu.Unlock()
						http.Error(w, "owner identity is ambiguous", 409)
						return
					}
					ownerKey = candidate
				}
			}
		}
		if _, ok := current.owners[ownerKey]; !ok {
			s.mu.Unlock()
			http.Error(w, "owner lease was already released", 409)
			return
		}
		lease := current.owners[ownerKey]
		stoppingPane := !byLabel && current.stop != nil && !current.stop.released && current.stop.label == lease.label
		if byLabel && current.stop != nil {
			s.mu.Unlock()
			http.Error(w, "pane stop is already in progress", 409)
			return
		}
		if byLabel && req.RequireSingle && (len(current.owners) != 1 || !current.seen.IsZero()) {
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "shared"})
			return
		}
		state := "detached"
		last := len(current.owners) == 1 && current.seen.IsZero()
		if stoppingPane {
			state = current.view.finishPaneDetach(last)
			if state == "detached" {
				current.stop.released = true
				current.stop.deadline = time.Now().Add(10 * time.Second)
			} else if state == "closing" {
				current.stop = nil
			} else {
				current.protected = true
				current.view.cancelPaneDetach(true)
				current.stop = nil
			}
		} else if last {
			if current.protected {
				state = "protected"
			} else {
				state = current.view.beginAutomaticClose()
			}
		}
		// A running pane whose automatic release was refused remains the owner,
		// so a transient busy state cannot revoke its heartbeat or strand it.
		if state == "closing" || state == "detached" || !byLabel || !req.RequireSingle {
			delete(current.owners, ownerKey)
			s.rememberOwnerReceipt(ownerKey, req.ID, req.BrowserID, state)
			if last && state != "closing" {
				current.protected = true
			}
		}
		s.records[req.ID] = current
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"state": state})
	case "/request-pane-stop":
		if !master || !found || req.HubEpoch == "" || req.HubEpoch != s.epoch || req.BrowserID != record.view.bridge.ID || req.OwnerLabel == "" {
			http.Error(w, "trusted pane owner identity required", 403)
			return
		}
		deadline := time.UnixMilli(req.StopUntilMS)
		if !deadline.After(time.Now()) || time.Until(deadline) > 30*time.Second {
			http.Error(w, "invalid pane stop deadline", 400)
			return
		}
		s.mu.Lock()
		current, ok := s.records[req.ID]
		if !ok || current.view != record.view {
			s.mu.Unlock()
			http.Error(w, "view changed", 409)
			return
		}
		if current.stop != nil {
			s.mu.Unlock()
			http.Error(w, "pane stop already pending; inspect before retrying", 409)
			return
		}
		matches := 0
		for _, owner := range current.owners {
			if owner.label == req.OwnerLabel {
				matches++
			}
		}
		if matches != 1 || ctx.Err() != nil {
			s.mu.Unlock()
			http.Error(w, "pane owner is unavailable or ambiguous", 409)
			return
		}
		state := "protected"
		if !current.protected {
			state = current.view.reservePaneDetach()
		}
		if state == "reserved" {
			current.stop = &paneStop{label: req.OwnerLabel, deadline: deadline}
			s.records[req.ID] = current
			state = "requested"
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"state": state})
	case "/ack-pane-stop":
		if !master || req.HubEpoch == "" || req.HubEpoch != s.epoch || req.BrowserID == "" || req.OwnerLabel == "" {
			http.Error(w, "trusted pane owner identity required", 403)
			return
		}
		s.mu.Lock()
		current, ok := s.records[req.ID]
		state := "absent"
		if ok {
			state = "unknown"
			if current.view.bridge.ID != req.BrowserID {
				state = "replaced"
			} else if current.stop != nil && current.stop.label == req.OwnerLabel && current.stop.released {
				current.view.cancelPaneDetach(false)
				current.stop = nil
				s.records[req.ID] = current
				state = "acknowledged"
			}
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"state": state})
	case "/owner-outcome":
		if req.HubEpoch == "" || req.HubEpoch != s.epoch || req.BrowserID == "" {
			http.Error(w, "owner generation changed", 403)
			return
		}
		state := "unknown"
		if owner && record.view.bridge.ID == req.BrowserID {
			state = "active"
		} else if released {
			state = receipt.state
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"state": state})
	case "/inspect":
		if !master || req.BrowserID == "" || req.HubEpoch == "" {
			http.Error(w, "trusted identity required", 403)
			return
		}
		state, ownerState := "absent", "absent"
		s.mu.Lock()
		current, exists := s.records[req.ID]
		if req.HubEpoch != s.epoch {
			state = "hub_changed"
		} else if exists {
			state = "live"
			if current.view.bridge.ID != req.BrowserID {
				state = "replaced"
			} else if current.view.bridge.Interaction().Closed {
				state = "closing"
			} else if current.protected {
				state = "protected"
			}
			if state != "replaced" && req.OwnerLabel != "" {
				matches := 0
				for _, owner := range current.owners {
					if owner.label == req.OwnerLabel {
						matches++
					}
				}
				if matches == 1 {
					ownerState = "present"
				} else if matches > 1 {
					ownerState = "ambiguous"
				}
			}
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"state": state, "owner": ownerState})
	default:
		http.NotFound(w, r)
	}
}

// rememberOwnerReceipt is called with s.mu held. Receipts let a holder observe
// an already accepted release without sending the destructive action again.
func (s *sharedServer) rememberOwnerReceipt(key, viewID, browserID, state string) {
	if s.receipts == nil {
		s.receipts = make(map[string]ownerReceipt)
	}
	if len(s.receipts) >= 4096 {
		for candidate, receipt := range s.receipts {
			if time.Since(receipt.at) >= 10*time.Minute {
				delete(s.receipts, candidate)
			}
		}
		if len(s.receipts) >= 4096 {
			for candidate := range s.receipts {
				delete(s.receipts, candidate)
				break
			}
		}
	}
	s.receipts[key] = ownerReceipt{viewID: viewID, browserID: browserID, state: state, at: time.Now()}
}

func (s *sharedServer) open(ctx context.Context, req sharedRequest) (sharedView, error) {
	s.launchMu.Lock()
	defer s.launchMu.Unlock()
	if req.ProxyServer != s.opts.Browser.ProxyServer {
		return sharedView{}, errors.New("shared profile is running with another proxy; close its views before changing the route")
	}
	if req.Owned {
		if req.OwnerLabel == "" {
			req.OwnerLabel = rand.Text()
		}
		if len(req.OwnerLabel) > 128 || strings.ContainsAny(req.OwnerLabel, "\x00\r\n") {
			return sharedView{}, errors.New("invalid owner label")
		}
	}
	s.mu.Lock()
	existing, exists := s.records[req.ID]
	count := len(s.records)
	if exists {
		select {
		case <-existing.view.done:
			s.mu.Unlock()
			return sharedView{}, errors.New("view is closing; inspect before reopening")
		default:
		}
		if existing.view.bridge.Interaction().Closed {
			s.mu.Unlock()
			return sharedView{}, errors.New("view is closing; inspect before reopening")
		}
		out := sharedView{ID: req.ID, Socket: existing.view.Socket(), BrowserID: existing.view.bridge.ID, OperatorKey: existing.key, HubEpoch: s.epoch}
		if req.Owned {
			out.OwnerKey = rand.Text() + rand.Text()
			if existing.owners == nil {
				existing.owners = make(map[string]sharedOwner)
			}
			for _, owner := range existing.owners {
				if owner.label == req.OwnerLabel {
					s.mu.Unlock()
					return sharedView{}, errors.New("owner label is already active; inspect before retrying")
				}
			}
			out.OwnerLabel = req.OwnerLabel
			existing.owners[out.OwnerKey] = sharedOwner{seen: time.Now(), label: req.OwnerLabel}
		} else {
			existing.seen = time.Now()
		}
		s.records[req.ID] = existing
		s.mu.Unlock()
		return out, nil
	}
	s.mu.Unlock()
	if count >= 64 {
		return sharedView{}, errors.New("browser view limit reached")
	}
	if s.hub == nil {
		hub, err := s.start(ctx, s.opts.Browser)
		if err != nil {
			return sharedView{}, err
		}
		s.hub = hub
	}
	socket := ViewSocket(s.opts.RuntimeDir, req.ID)
	if err := ensureEndpointAvailable(ctx, socket); err != nil {
		switch {
		case errors.Is(err, errEndpointLive):
			return sharedView{}, errors.New("view endpoint is already live")
		case errors.Is(err, errEndpointNotSocket):
			return sharedView{}, errors.New("view endpoint is not a socket")
		default:
			return sharedView{}, err
		}
	}
	openView := s.hub.OpenView
	if s.openView != nil {
		openView = s.openView
	}
	view, err := openView(ctx, ViewOptions{Socket: socket, URL: req.URL})
	if err != nil {
		return sharedView{}, err
	}
	key := rand.Text() + rand.Text()
	out := sharedView{ID: req.ID, Socket: socket, BrowserID: view.bridge.ID, OperatorKey: key, Created: true, HubEpoch: s.epoch}
	record := sharedRecord{view: view, key: key}
	if req.Owned {
		out.OwnerKey = rand.Text() + rand.Text()
		out.OwnerLabel = req.OwnerLabel
		record.owners = map[string]sharedOwner{out.OwnerKey: {seen: time.Now(), label: req.OwnerLabel}}
	} else {
		record.seen = time.Now()
	}
	s.mu.Lock()
	s.records[req.ID] = record
	s.mu.Unlock()
	go func() {
		_ = view.Wait()
		s.mu.Lock()
		if record := s.records[req.ID]; record.view == view {
			delete(s.records, req.ID)
		}
		s.last = time.Now()
		s.mu.Unlock()
	}()
	return out, nil
}

func (s *sharedServer) expireViews(now time.Time) {
	s.mu.Lock()
	for id, record := range s.records {
		expired := false
		if record.stop != nil && !now.Before(record.stop.deadline) {
			protect := record.stop.delivered && !record.stop.released
			record.view.cancelPaneDetach(protect)
			if protect {
				record.protected = true
			}
			record.stop = nil
		}
		if !record.seen.IsZero() && now.Sub(record.seen) > 2*time.Minute {
			record.seen = time.Time{}
			expired = true
		}
		for key, owner := range record.owners {
			if now.Sub(owner.seen) > 2*time.Minute {
				delete(record.owners, key)
				expired = true
			}
		}
		if expired && record.seen.IsZero() && len(record.owners) == 0 && !record.protected {
			if state := record.view.beginAutomaticClose(); state != "closing" {
				record.protected = true
			}
		}
		s.records[id] = record
	}
	s.mu.Unlock()
}

// KeepAlive maintains only this owner's lease. A reconnect is an attachment,
// not an owner, and never sends a heartbeat.
func (v *RemoteView) KeepAlive(ctx context.Context) func() {
	stop, _ := v.keepAlive(ctx, 15*time.Second, false)
	return stop
}

// KeepAlivePane also delivers a trusted parent's request for this exact pane
// owner to leave. The request is not a quit for another holder's view.
func (v *RemoteView) KeepAlivePane(ctx context.Context) (func(), <-chan struct{}) {
	return v.keepAlive(ctx, 500*time.Millisecond, true)
}

func (v *RemoteView) keepAlive(ctx context.Context, interval time.Duration, watchStop bool) (func(), <-chan struct{}) {
	if v == nil || v.ownerKey == "" && !v.legacyOwner {
		return func() {}, nil
	}
	life, cancel := context.WithCancel(ctx)
	var requests chan struct{}
	if watchStop && v.ownerKey != "" {
		requests = make(chan struct{}, 1)
	}
	go func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			op, stop := context.WithTimeout(life, 3*time.Second)
			key, path := v.key, "/heartbeat"
			if v.ownerKey != "" {
				key, path = v.ownerKey, "/owner-heartbeat"
			}
			raw, err := sharedCall(op, v.hub, key, path, sharedRequest{ID: v.id, BrowserID: v.BrowserID})
			stop()
			if err != nil {
				return
			}
			if requests != nil {
				var response struct {
					StopRequested bool `json:"stopRequested"`
				}
				if json.Unmarshal(raw, &response) == nil && response.StopRequested {
					select {
					case requests <- struct{}{}:
					case <-life.Done():
					}
					return
				}
			}
			select {
			case <-life.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return cancel, requests
}

// OpenShared authenticates a trusted frontend and opens/reconnects only its
// conversation's view. The returned operator capability must remain private.
func OpenShared(ctx context.Context, opts SharedOptions, id, url string) (*RemoteView, error) {
	return connectShared(ctx, opts, id, url, "", false, false)
}

// OpenSharedOwned atomically acquires an independent owner lease, even when the
// view already exists. Releasing it cannot close a view with another owner.
func OpenSharedOwned(ctx context.Context, opts SharedOptions, id, url string, ownerLabel ...string) (*RemoteView, error) {
	label := ""
	if len(ownerLabel) > 0 {
		label = ownerLabel[0]
	}
	view, err := connectShared(ctx, opts, id, url, label, false, true)
	var response *sharedHTTPError
	if errors.As(err, &response) && response.status == http.StatusNotFound {
		return nil, errors.New("running browser hub does not support owner leases; close its views and restart the hub before opening")
	}
	return view, err
}

// ReconnectShared never launches, navigates, changes proxy or creates a view.
func ReconnectShared(ctx context.Context, opts SharedOptions, id string) (*RemoteView, error) {
	return connectShared(ctx, opts, id, "", "", true, false)
}

func connectShared(ctx context.Context, opts SharedOptions, id, url, ownerLabel string, reconnect, owned bool) (*RemoteView, error) {
	data, err := readSharedToken(filepath.Join(opts.StateDir, "hub.auth"))
	if err != nil {
		return nil, err
	}
	path := "/open"
	if reconnect {
		path = "/reconnect"
	} else if owned {
		path = "/open-owned"
	}
	raw, err := sharedCall(ctx, SharedSocket(opts.RuntimeDir), string(data), path, sharedRequest{ID: id, URL: url, ProxyServer: opts.Browser.ProxyServer, OwnerLabel: ownerLabel})
	if err != nil {
		return nil, err
	}
	var out sharedView
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out.ID != id || out.Socket != ViewSocket(opts.RuntimeDir, id) || out.BrowserID == "" || out.OperatorKey == "" {
		return nil, errors.New("shared browser returned an invalid view identity")
	}
	if owned && (out.OwnerKey == "" || out.HubEpoch == "" || out.OwnerLabel == "" || ownerLabel != "" && out.OwnerLabel != ownerLabel) {
		return nil, errors.New("shared browser does not support owner leases; close the old hub and retry")
	}
	return &RemoteView{Socket: out.Socket, BrowserID: out.BrowserID, HubEpoch: out.HubEpoch, OwnerLabel: out.OwnerLabel, id: id, key: out.OperatorKey, hub: SharedSocket(opts.RuntimeDir), ownerKey: out.OwnerKey, created: out.Created, legacyOwner: !owned && !reconnect}, nil
}

// Owns reports whether this handle carries an independent private owner lease.
func (v *RemoteView) Owns() bool { return v != nil && v.ownerKey != "" }

// LegacyOwner identifies an old-style OpenShared handle, not a reconnect.
func (v *RemoteView) LegacyOwner() bool { return v != nil && v.legacyOwner }

// Created reports whether this open created the view rather than joining it.
func (v *RemoteView) Created() bool { return v != nil && v.created }

// OwnerOutcome queries a specific lease without renewing it or requesting
// another release. The hub keeps bounded receipts after a successful release.
func (v *RemoteView) OwnerOutcome(ctx context.Context) (string, error) {
	if v == nil || v.ownerKey == "" || v.HubEpoch == "" {
		return "unknown", errors.New("browser owner identity required")
	}
	raw, err := sharedCall(ctx, v.hub, v.ownerKey, "/owner-outcome", sharedRequest{ID: v.id, BrowserID: v.BrowserID, HubEpoch: v.HubEpoch})
	if err != nil {
		return "unknown", err
	}
	var response struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return "unknown", err
	}
	switch response.State {
	case "active", "detached", "closing", "protected", "busy":
		return response.State, nil
	default:
		return "unknown", errors.New("owner release outcome is unknown")
	}
}

// Release drops this exact owner once. The returned state is detached, closing,
// protected, busy or unknown; closing is not proof that shutdown completed.
// Once dispatched, a failed request is never automatically resent.
func (v *RemoteView) Release(ctx context.Context) (string, error) {
	if v == nil || v.ownerKey == "" {
		return "unknown", errors.New("browser view has no owner lease")
	}
	v.releaseMu.Lock()
	defer v.releaseMu.Unlock()
	if v.releaseDispatched {
		return "unknown", errors.New("owner release already dispatched; inspect the exact view")
	}
	if err := ctx.Err(); err != nil {
		return "unknown", err
	}
	prior, err := v.OwnerOutcome(ctx)
	if err != nil {
		return "unknown", err
	}
	if prior != "active" {
		return prior, nil // another trusted owner already released this exact lease
	}
	v.releaseDispatched = true
	raw, err := sharedCall(ctx, v.hub, v.ownerKey, "/release-owner", sharedRequest{ID: v.id, BrowserID: v.BrowserID})
	if err != nil {
		if ctx.Err() == nil {
			if outcome, queryErr := v.OwnerOutcome(ctx); queryErr == nil && outcome != "active" {
				return outcome, nil
			}
		}
		return "unknown", err
	}
	var response struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return "unknown", err
	}
	switch response.State {
	case "detached", "closing", "protected", "busy", "unknown":
		return response.State, nil
	default:
		return "unknown", errors.New("invalid owner release response")
	}
}

// InspectShared reads one exact identity without renewing any owner lease.
// An absent view, a replacement, and a closing/protected view are distinct.
func InspectShared(ctx context.Context, opts SharedOptions, id, browserID, hubEpoch string) (string, error) {
	state, _, err := inspectShared(ctx, opts, id, browserID, hubEpoch, "")
	return state, err
}

// InspectSharedOwner also reports whether the exact non-secret owner label is
// present. It is an observation only and does not acquire or renew a lease.
func InspectSharedOwner(ctx context.Context, opts SharedOptions, id, browserID, hubEpoch, ownerLabel string) (string, string, error) {
	if ownerLabel == "" {
		return "unknown", "unknown", errors.New("browser owner identity required")
	}
	return inspectShared(ctx, opts, id, browserID, hubEpoch, ownerLabel)
}

func inspectShared(ctx context.Context, opts SharedOptions, id, browserID, hubEpoch, ownerLabel string) (string, string, error) {
	if browserID == "" || hubEpoch == "" {
		return "unknown", "unknown", errors.New("browser identity required")
	}
	data, err := readSharedToken(filepath.Join(opts.StateDir, "hub.auth"))
	if err != nil {
		return "unknown", "unknown", err
	}
	raw, err := sharedCall(ctx, SharedSocket(opts.RuntimeDir), string(data), "/inspect", sharedRequest{ID: id, BrowserID: browserID, HubEpoch: hubEpoch, OwnerLabel: ownerLabel})
	if err != nil {
		return "unknown", "unknown", err
	}
	var response struct {
		State string `json:"state"`
		Owner string `json:"owner"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return "unknown", "unknown", err
	}
	switch response.State {
	case "absent", "live", "closing", "protected", "replaced", "hub_changed":
		if ownerLabel != "" && response.Owner != "present" && response.Owner != "absent" && response.Owner != "ambiguous" {
			return "unknown", "unknown", errors.New("invalid browser owner inspection response")
		}
		return response.State, response.Owner, nil
	default:
		return "unknown", "unknown", errors.New("invalid browser inspection response")
	}
}

// ReleaseSharedOwner lets a trusted runtime release one exact owner after it
// independently proved the owning pane or task. It never targets another view
// generation. With requireSingle, a co-owned view is left untouched.
func ReleaseSharedOwner(ctx context.Context, opts SharedOptions, id, browserID, hubEpoch, ownerLabel string, requireSingle bool) (string, error) {
	if browserID == "" || hubEpoch == "" || ownerLabel == "" {
		return "unknown", errors.New("browser owner identity required")
	}
	data, err := readSharedToken(filepath.Join(opts.StateDir, "hub.auth"))
	if err != nil {
		return "unknown", err
	}
	raw, err := sharedCall(ctx, SharedSocket(opts.RuntimeDir), string(data), "/release-owner-by-label", sharedRequest{ID: id, BrowserID: browserID, HubEpoch: hubEpoch, OwnerLabel: ownerLabel, RequireSingle: requireSingle})
	if err != nil {
		return "unknown", err
	}
	var response struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return "unknown", err
	}
	switch response.State {
	case "detached", "closing", "protected", "busy", "shared", "unknown":
		return response.State, nil
	default:
		return "unknown", errors.New("invalid owner release response")
	}
}

// RequestSharedPaneStop asks one exact pane owner to finish its own input loop
// and release its lease. The hub reserves the view against concurrent pause or
// mutation first. A request is never automatically retried after an error.
func RequestSharedPaneStop(ctx context.Context, opts SharedOptions, id, browserID, hubEpoch, ownerLabel string) (string, error) {
	if ctx == nil {
		return "unknown", errors.New("browser pane stop context required")
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 10*time.Second {
		deadline = time.Now().Add(10 * time.Second)
	}
	return sharedPaneStopCall(ctx, opts, "/request-pane-stop", sharedRequest{ID: id, BrowserID: browserID, HubEpoch: hubEpoch, OwnerLabel: ownerLabel, StopUntilMS: deadline.UnixMilli()})
}

// AckSharedPaneStop releases the temporary detach reservation only after the
// trusted caller has independently confirmed the exact pane's process exit.
func AckSharedPaneStop(ctx context.Context, opts SharedOptions, id, browserID, hubEpoch, ownerLabel string) (string, error) {
	return sharedPaneStopCall(ctx, opts, "/ack-pane-stop", sharedRequest{ID: id, BrowserID: browserID, HubEpoch: hubEpoch, OwnerLabel: ownerLabel})
}

func sharedPaneStopCall(ctx context.Context, opts SharedOptions, path string, req sharedRequest) (string, error) {
	if ctx == nil || req.BrowserID == "" || req.HubEpoch == "" || req.OwnerLabel == "" {
		return "unknown", errors.New("browser pane owner identity required")
	}
	data, err := readSharedToken(filepath.Join(opts.StateDir, "hub.auth"))
	if err != nil {
		return "unknown", err
	}
	raw, err := sharedCall(ctx, SharedSocket(opts.RuntimeDir), string(data), path, req)
	if err != nil {
		return "unknown", err
	}
	var response struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return "unknown", err
	}
	switch response.State {
	case "requested", "acknowledged", "absent", "replaced", "protected", "busy", "closing", "unknown":
		return response.State, nil
	default:
		return "unknown", errors.New("invalid browser pane stop response")
	}
}

func readSharedToken(path string) ([]byte, error) {
	if err := transport.ValidateFile(path); err != nil {
		return nil, errors.New("invalid shared credential permissions")
	}
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if st.Size() > 256 {
		return nil, errors.New("invalid shared credential permissions")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) {
		return nil, errors.New("shared credential changed")
	}
	return io.ReadAll(io.LimitReader(f, 257))
}

func SharedReady(ctx context.Context, runtimeDir string) bool {
	raw, err := sharedCall(ctx, SharedSocket(runtimeDir), "", "/health", nil)
	if err != nil {
		return false
	}
	var out struct {
		Protocol string `json:"protocol"`
	}
	return json.Unmarshal(raw, &out) == nil && out.Protocol == SharedProtocol
}

func (v *RemoteView) SendOperatorInput(ctx context.Context, in OperatorInput) error {
	if in.BrowserID != v.BrowserID {
		return errors.New("operator input belongs to another view")
	}
	_, err := sharedCall(ctx, v.hub, v.key, "/input", sharedRequest{ID: v.id, Input: &in})
	return err
}

func (v *RemoteView) OperatorAction(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	return sharedCall(ctx, v.hub, v.key, "/operator-action", sharedRequest{ID: v.id, Action: raw})
}

// Close releases an owned lease, or explicitly requests quit for a legacy
// owner. A reconnect is only an attachment and cannot close another owner.
func (v *RemoteView) Close() error {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if v.Owns() {
		state, err := v.Release(ctx)
		if err != nil {
			return err
		}
		if state != "closing" && state != "detached" {
			return fmt.Errorf("browser view left open: %s", state)
		}
		return nil
	}
	if !v.LegacyOwner() {
		return errors.New("borrowed browser attachment cannot close a view")
	}
	raw, _ := json.Marshal(map[string]any{"id": "close-view", "action": "quit", "params": map[string]any{}, "target": map[string]string{"browserId": v.BrowserID}})
	response, err := v.OperatorAction(ctx, raw)
	if err != nil {
		return err
	}
	var result struct {
		OK    bool `json:"ok"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response, &result); err != nil {
		return err
	}
	if !result.OK {
		if result.Error != nil {
			return errors.New(result.Error.Message)
		}
		return errors.New("browser quit was not accepted")
	}
	return nil
}

type sharedHTTPError struct {
	status  int
	message string
}

func (e *sharedHTTPError) Error() string { return "shared browser: " + e.message }

func sharedCall(ctx context.Context, socket, key, path string, body any) ([]byte, error) {
	if err := transport.Validate(socket); err != nil {
		return nil, errors.New("untrusted shared browser socket")
	}
	var encoded []byte
	var err error
	if body != nil {
		encoded, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	method := http.MethodPost
	if body == nil {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	httpTransport := &http.Transport{Proxy: nil, DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
		return transport.Dial(c, socket)
	}}
	defer httpTransport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: httpTransport}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 16<<20 {
		return nil, errors.New("shared browser reply exceeds limit")
	}
	if resp.StatusCode != 200 {
		return nil, &sharedHTTPError{status: resp.StatusCode, message: strings.TrimSpace(string(data))}
	}
	return data, nil
}
