// Package mcp is a minimal client of the Model Context Protocol, Streamable
// HTTP transport: initialize, then tools/call. It reads JSON and SSE responses
// and follows a session id when the server sets one (stateless servers, like
// RedAmon's, set none).
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ProtocolVersion is the version asked for in initialize
const ProtocolVersion = "2025-06-18"

const (
	maxResponseBytes = 32 << 20 // a tool result is JSON in text: large graph pages fit
	maxErrorBytes    = 64 << 10
)

// ServerInfo describes the server after initialize
type ServerInfo struct {
	Name            string
	Version         string
	ProtocolVersion string
}

// Client talks to one MCP endpoint. It is safe for concurrent use.
type Client struct {
	endpoint   string
	token      string
	http       *http.Client
	clientName string
	clientVer  string

	mu       sync.Mutex
	ready    bool
	session  string
	protocol string
	server   ServerInfo
	nextID   atomic.Int64
}

// New returns a client; nothing is sent before the first call
func New(endpoint, token string, hc *http.Client, clientName, clientVersion string) *Client {
	return &Client{endpoint: endpoint, token: token, http: hc, clientName: clientName, clientVer: clientVersion}
}

// HTTPError is an HTTP status other than 2xx, with the JSON-RPC error of the body if any
type HTTPError struct {
	Status  int
	Code    int
	Message string
}

func (e *HTTPError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, msg)
}

// RPCError is a JSON-RPC error answered with HTTP 200
type RPCError struct {
	Code    int
	Message string
}

func (e *RPCError) Error() string { return fmt.Sprintf("JSON-RPC error %d: %s", e.Code, e.Message) }

// ToolError is a tool result flagged isError: the tool ran and refused or failed
type ToolError struct {
	Tool    string
	Message string
}

func (e *ToolError) Error() string { return e.Tool + ": " + e.Message }

var retryIn = regexp.MustCompile(`(?i)try again in (\d+)\s*s`)

// RetryAfter reads "Try again in Ns" from a rate limit refusal
func RetryAfter(err error) (time.Duration, bool) {
	var t *ToolError
	if errors.As(err, &t) {
		if m := retryIn.FindStringSubmatch(t.Message); m != nil {
			n, _ := strconv.Atoi(m[1])
			return time.Duration(n) * time.Second, true
		}
	}
	return 0, false
}

// Server returns what the server said about itself, after the first call
func (c *Client) Server() ServerInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.server
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Initialize runs the handshake, again if it already ran
func (c *Client) Initialize(ctx context.Context) (ServerInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready, c.session, c.protocol = false, "", ""

	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": c.clientName, "version": c.clientVer},
	}
	raw, resp, err := c.call(ctx, "initialize", params)
	if err != nil {
		return ServerInfo{}, fmt.Errorf("initialize: %w", err)
	}
	var res struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.ProtocolVersion == "" {
		return ServerInfo{}, errors.New("initialize: the server answered something that is not an MCP initialize result")
	}
	c.session = resp.Header.Get("Mcp-Session-Id")
	c.protocol = res.ProtocolVersion
	c.server = ServerInfo{Name: res.ServerInfo.Name, Version: res.ServerInfo.Version, ProtocolVersion: res.ProtocolVersion}

	if err := c.notify(ctx, "notifications/initialized"); err != nil {
		return ServerInfo{}, fmt.Errorf("initialized notification: %w", err)
	}
	c.ready = true
	return c.server, nil
}

func (c *Client) ensure(ctx context.Context) error {
	c.mu.Lock()
	ready := c.ready
	c.mu.Unlock()
	if ready {
		return nil
	}
	_, err := c.Initialize(ctx)
	return err
}

// CallTool calls a tool and decodes its JSON result into out (nil: ignore it).
// A tool refusal is a *ToolError.
func (c *Client) CallTool(ctx context.Context, name string, args any, out any) error {
	if args == nil {
		args = map[string]any{}
	}
	params := map[string]any{"name": name, "arguments": args}
	if err := c.ensure(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	raw, _, err := c.call(ctx, "tools/call", params)
	session := c.session
	c.mu.Unlock()

	// a server with sessions answers 404 once it forgot ours: start a new one, once
	var h *HTTPError
	if session != "" && errors.As(err, &h) && h.Status == http.StatusNotFound {
		if _, err = c.Initialize(ctx); err != nil {
			return err
		}
		c.mu.Lock()
		raw, _, err = c.call(ctx, "tools/call", params)
		c.mu.Unlock()
	}
	if err != nil {
		return err
	}

	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("%s: unreadable tool result: %w", name, err)
	}
	var text strings.Builder
	for _, block := range res.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	if res.IsError {
		msg := strings.TrimSpace(text.String())
		if msg == "" {
			msg = "the tool failed without a message"
		}
		return &ToolError{Tool: name, Message: msg}
	}
	if out == nil {
		return nil
	}
	if len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		return json.Unmarshal(res.StructuredContent, out)
	}
	if err := json.Unmarshal([]byte(text.String()), out); err != nil {
		return fmt.Errorf("%s: the result is not the expected JSON: %w", name, err)
	}
	return nil
}

// call sends a request and returns its result; c.mu must be held
func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, *http.Response, error) {
	id := c.nextID.Add(1)
	resp, err := c.post(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, resp, httpError(resp)
	}

	msg, err := readResponse(resp, strconv.FormatInt(id, 10))
	if err != nil {
		return nil, resp, fmt.Errorf("%s: %w", method, err)
	}
	if msg.Error != nil {
		return nil, resp, &RPCError{Code: msg.Error.Code, Message: msg.Error.Message}
	}
	return msg.Result, resp, nil
}

// notify sends a notification; c.mu must be held
func (c *Client) notify(ctx context.Context, method string) error {
	resp, err := c.post(ctx, map[string]any{"jsonrpc": "2.0", "method": method})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBytes))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return httpError(resp)
	}
	return nil
}

func (c *Client) post(ctx context.Context, msg any) (*http.Response, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", c.clientName+"/"+c.clientVer)
	if c.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", c.protocol)
	}
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	return c.http.Do(req)
}

func httpError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	e := &HTTPError{Status: resp.StatusCode}
	var msg rpcMessage
	if json.Unmarshal(data, &msg) == nil && msg.Error != nil {
		e.Code, e.Message = msg.Error.Code, msg.Error.Message
	} else if text := strings.TrimSpace(string(data)); text != "" && len(text) < 300 && !strings.HasPrefix(text, "<") {
		e.Message = text
	}
	return e
}

// readResponse finds the response with this id in a JSON body or an SSE stream
func readResponse(resp *http.Response, id string) (*rpcMessage, error) {
	ctype, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	body := io.LimitReader(resp.Body, maxResponseBytes)
	match := func(data []byte) (*rpcMessage, bool) {
		var msg rpcMessage
		if json.Unmarshal(data, &msg) != nil || msg.Method != "" {
			return nil, false // not a response: a notification or a request of the server
		}
		return &msg, string(bytes.TrimSpace(msg.ID)) == id || (msg.Error != nil && string(msg.ID) == "null")
	}

	switch ctype {
	case "application/json":
		data, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		if msg, ok := match(data); ok {
			return msg, nil
		}
		return nil, errors.New("the response does not answer the request")
	case "text/event-stream":
		r := bufio.NewReader(body)
		var event bytes.Buffer
		for {
			line, err := r.ReadBytes('\n')
			trimmed := bytes.TrimRight(line, "\r\n")
			switch {
			case len(trimmed) == 0 && len(line) > 0: // end of an event
				if msg, ok := match(event.Bytes()); ok {
					return msg, nil
				}
				event.Reset()
			case bytes.HasPrefix(trimmed, []byte("data:")):
				if event.Len() > 0 {
					event.WriteByte('\n')
				}
				event.Write(bytes.TrimPrefix(bytes.TrimPrefix(trimmed, []byte("data:")), []byte(" ")))
			}
			if err != nil {
				if msg, ok := match(event.Bytes()); ok {
					return msg, nil
				}
				if err == io.EOF {
					return nil, errors.New("the event stream ended without the response")
				}
				return nil, err
			}
		}
	}
	return nil, fmt.Errorf("unexpected content type %q", resp.Header.Get("Content-Type"))
}
