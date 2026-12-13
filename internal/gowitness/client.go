// Package gowitness is a client of the gowitness integration API
// (/api/integrations/self, see INTEGRATIONS.md in the gowitness fork).
package gowitness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const (
	basePath     = "/api/integrations/self"
	maxBodyBytes = 8 << 20
)

// Client talks to one gowitness server with one integration key
type Client struct {
	base      string
	key       string
	http      *http.Client // requests with a timeout
	long      *http.Client // long polls, bounded by their context
	userAgent string
}

// New returns a client. long is used for the long polls and must have no
// timeout shorter than a poll.
func New(baseURL, key string, short, long *http.Client, userAgent string) *Client {
	return &Client{base: baseURL + basePath, key: key, http: short, long: long, userAgent: userAgent}
}

// Error is an answer other than 2xx
type Error struct {
	Status     int
	Message    string
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("gowitness: HTTP %d: %s", e.Status, msg)
}

// Unauthorized reports a rejected integration key
func Unauthorized(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusUnauthorized
}

// QueueFull reports that gowitness has too many scans waiting
func QueueFull(err error) (time.Duration, bool) {
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusTooManyRequests {
		return e.RetryAfter, true
	}
	return 0, false
}

func (c *Client) do(ctx context.Context, hc *http.Client, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("gowitness: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return fmt.Errorf("gowitness: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		e := &Error{Status: resp.StatusCode}
		var msg struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &msg) == nil {
			e.Message = msg.Error
		}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			e.RetryAfter = time.Duration(s) * time.Second
		}
		if resp.StatusCode == http.StatusNotFound && e.Message == "" {
			e.Message = "no integration API here: is this the gowitness fork with integrations, and GOWITNESS_URL its address?"
		}
		return e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("gowitness: unexpected answer to %s %s: %w", method, path, err)
	}
	return nil
}

// Identity is the integration the key belongs to
type Identity struct {
	ID               uint   `json:"id"`
	Name             string `json:"name"`
	GowitnessVersion string `json:"gowitness_version"`
	Limits           struct {
		MaxURLsPerScan  int `json:"max_urls_per_scan"`
		MaxFilterURLs   int `json:"max_filter_urls"`
		MaxWaitSeconds  int `json:"max_wait_seconds"`
		MaxLabelLength  int `json:"max_label_length"`
		ScansAtOnceRuns int `json:"scans_running_at_once"`
	} `json:"limits"`
}

// Whoami checks the key and reads the server limits
func (c *Client) Whoami(ctx context.Context) (*Identity, error) {
	var out Identity
	return &out, c.do(ctx, c.http, http.MethodGet, "", nil, &out)
}

// Status is what the Integrations tab of gowitness shows
type Status struct {
	Version    string     `json:"version"`
	State      string     `json:"state"` // starting, idle, syncing, scanning, error, stopped
	Message    string     `json:"message"`
	LastSyncAt *time.Time `json:"last_sync_at,omitempty"`
	Stats      Stats      `json:"stats"`
}

// Stats are name / value pairs, shown in this order
type Stats []Stat

// Stat is one entry of Stats
type Stat struct {
	Name  string
	Value any // string, number or bool
}

// MarshalJSON writes the stats as an object, in their order
func (s Stats) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, st := range s {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(st.Name)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(st.Value)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// ReportStatus updates the state shown in gowitness
func (c *Client) ReportStatus(ctx context.Context, s Status) error {
	return c.do(ctx, c.http, http.MethodPost, "/status", s, nil)
}

// Wait holds until "Sync now" is clicked in gowitness (true) or the timeout (false)
func (c *Client) Wait(ctx context.Context, timeout time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	var out struct {
		Sync bool `json:"sync"`
	}
	err := c.do(ctx, c.long, http.MethodGet, "/wait?timeout="+strconv.Itoa(int(timeout.Seconds())), nil, &out)
	return out.Sync, err
}

// Filtered is the answer of Filter
type Filtered struct {
	New     []string `json:"new"`
	Known   int      `json:"known"`
	Invalid []string `json:"invalid"`
}

// Filter keeps the URLs gowitness does not know yet
func (c *Client) Filter(ctx context.Context, urls []string, rescanAfter, retryAfter time.Duration) (*Filtered, error) {
	var out Filtered
	in := map[string]any{
		"urls":               urls,
		"rescan_after_hours": rescanAfter.Hours(),
		"retry_after_hours":  retryAfter.Hours(),
	}
	return &out, c.do(ctx, c.http, http.MethodPost, "/filter", in, &out)
}

// ScanOptions are the browser options of a scan; zero values keep the defaults
type ScanOptions struct {
	Threads   int    `json:"threads,omitempty"`
	Timeout   int    `json:"timeout,omitempty"`
	Delay     int    `json:"delay,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
	Proxy     string `json:"proxy,omitempty"`
}

// Scan is a scan as gowitness reports it
type Scan struct {
	ID      string `json:"scan_id"`
	Status  string `json:"status"` // queued, running or done
	Label   string `json:"label"`
	Targets int    `json:"targets"`
	Stored  int    `json:"results_stored"`
}

// StartScan queues a scan of these URLs with this label
func (c *Client) StartScan(ctx context.Context, urls []string, label string, opts ScanOptions) (*Scan, error) {
	var out Scan
	in := map[string]any{"urls": urls, "label": label}
	if opts != (ScanOptions{}) {
		in["options"] = opts
	}
	return &out, c.do(ctx, c.http, http.MethodPost, "/scans", in, &out)
}

// Scans lists the recent scans of the integration, newest first
func (c *Client) Scans(ctx context.Context) ([]Scan, error) {
	var out struct {
		Scans []Scan `json:"scans"`
	}
	return out.Scans, c.do(ctx, c.http, http.MethodGet, "/scans", nil, &out)
}
