package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/getan/kitty-browse/internal/transport"
)

// Capture requests a screenshot through endpoint.
func Capture(ctx context.Context, endpoint string, fullPage bool) ([]byte, error) {
	if ctx == nil {
		return nil, errors.New("capture context is nil")
	}
	if endpoint == "" {
		return nil, errors.New("control socket path is empty")
	}
	httpTransport := &http.Transport{
		Proxy:                 nil,
		DisableCompression:    true,
		ResponseHeaderTimeout: 17 * time.Second,
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			return transport.Dial(dialCtx, endpoint)
		},
	}
	defer httpTransport.CloseIdleConnections()
	client := &http.Client{Transport: httpTransport, Timeout: clientTimeout}
	target := "http://unix/screenshot"
	if fullPage {
		target += "?fullPage=true"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("create screenshot request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request screenshot: %w", err)
	}
	defer resp.Body.Close()
	return readCaptureResponse(resp)
}

// Info requests browser information through endpoint.
func Info(ctx context.Context, endpoint string) (json.RawMessage, error) {
	return requestJSON(ctx, endpoint, http.MethodGet, "/v1/info", nil)
}

// Action sends an action request through endpoint. A valid JSON response is
// returned even when its HTTP status indicates an API error, so callers can
// inspect the API error envelope.
func Action(ctx context.Context, endpoint string, request json.RawMessage) (json.RawMessage, error) {
	return requestJSON(ctx, endpoint, http.MethodPost, "/v1/actions", request)
}

// Quit asks the browser on endpoint to shut down gracefully. The reply is the
// last document the endpoint serves: the host tears itself down only after the
// answer has been flushed.
func Quit(ctx context.Context, endpoint string) error {
	raw, err := requestJSON(ctx, endpoint, http.MethodPost, "/v1/quit", nil)
	if err != nil {
		return err
	}
	var response struct {
		OK     bool `json:"ok"`
		Result struct {
			Quitting bool `json:"quitting"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return fmt.Errorf("control API returned an invalid quit response: %w", err)
	}
	if !response.OK || !response.Result.Quitting {
		return errors.New("control API did not confirm shutdown")
	}
	return nil
}

func requestJSON(ctx context.Context, endpoint, method, path string, body json.RawMessage) (json.RawMessage, error) {
	if ctx == nil {
		return nil, errors.New("control context is nil")
	}
	if endpoint == "" {
		return nil, errors.New("control socket path is empty")
	}
	httpTransport := &http.Transport{
		Proxy:                 nil,
		DisableCompression:    true,
		ResponseHeaderTimeout: apiTimeout + 2*time.Second,
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			return transport.Dial(dialCtx, endpoint)
		},
	}
	defer httpTransport.CloseIdleConnections()
	client := &http.Client{Transport: httpTransport, Timeout: apiClientTimeout}
	reader := bytes.NewReader(nil)
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://unix"+path, reader)
	if err != nil {
		return nil, fmt.Errorf("create control API request: %w", err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request control API: %w", err)
	}
	defer resp.Body.Close()
	return readJSONResponse(resp)
}

func readJSONResponse(resp *http.Response) (json.RawMessage, error) {
	if resp.ContentLength > maxJSONSize {
		return nil, fmt.Errorf("control API response exceeds %d bytes", maxJSONSize)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONSize+1))
	if err != nil {
		return nil, fmt.Errorf("read control API response: %w", err)
	}
	if len(body) > maxJSONSize {
		return nil, fmt.Errorf("control API response exceeds %d bytes", maxJSONSize)
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("control API returned %s with an invalid JSON body", resp.Status)
	}
	return json.RawMessage(body), nil
}
