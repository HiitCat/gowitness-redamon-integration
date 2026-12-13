// Package syncer is the loop of the integration: it reads the web services
// that RedAmon found and has gowitness capture the new ones.
//
// RedAmon is polled, adaptively: every POLL_ACTIVE while a recon runs on a
// followed project, every POLL_IDLE otherwise, and at once when "Sync now" is
// clicked in gowitness (a long poll waits for it). A sync costs one
// get_recon_status and one small fingerprint query per project; the web
// services are only read again when the fingerprint changed.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/HiitCat/gowitness-redamon-integration/internal/config"
	"github.com/HiitCat/gowitness-redamon-integration/internal/gowitness"
	"github.com/HiitCat/gowitness-redamon-integration/internal/mcp"
	"github.com/HiitCat/gowitness-redamon-integration/internal/redamon"
)

const (
	maxURLsPerProject = 100000
	maxMessage        = 500
	reportTimeout     = 10 * time.Second
	scanProgressEvery = 15 * time.Second // while scans run, how often their state is checked
)

// Syncer keeps the state between syncs. Run, Once and Check are not meant to
// run at the same time.
type Syncer struct {
	cfg     *config.Config
	red     *redamon.Client
	gw      *gowitness.Client
	log     *slog.Logger
	version string

	syncNow chan struct{}

	// limits of the gowitness server, from whoami
	maxScanURLs   int
	maxFilterURLs int
	maxLabel      int
	maxWait       time.Duration

	projects  map[string]*project // followed projects, by RedAmon id
	sentTotal int
	lastSync  *time.Time
	lastStats gowitness.Stats // shown again while a sync runs
	lastOut   *outcome        // last successful sync, for the scan progress updates
	scanning  int             // scans of the integration in progress at the last report
}

type project struct {
	redamon.Project
	fp     redamon.Fingerprint
	readAt time.Time // last time its web services were read and sent
	urls   int       // web services in RedAmon at that time
}

// New returns a syncer
func New(cfg *config.Config, red *redamon.Client, gw *gowitness.Client, log *slog.Logger, version string) *Syncer {
	return &Syncer{
		cfg: cfg, red: red, gw: gw, log: log, version: version,
		syncNow:     make(chan struct{}, 1),
		maxScanURLs: 4096, maxFilterURLs: 20000, maxLabel: 128, maxWait: 50 * time.Second,
		projects: map[string]*project{},
	}
}

// outcome sums up one sync
type outcome struct {
	followed   int
	active     []string // "acme: running, phase 4/7 (http_probe)"
	urls       int      // web services of the followed projects in RedAmon
	sent       int      // URLs sent to gowitness by this sync
	scans      int      // scans started by this sync
	warnings   []string // problems with one project, the others were synced
	retryAfter time.Duration
	note       string // why nothing is followed, when that is the case
}

// syncError is a sync that could not run, with the delay before the next try
type syncError struct {
	err         error
	msg         string
	retry       time.Duration // 0: the usual backoff
	rateLimited bool          // not a failure: RedAmon asks to come back later
}

func (e *syncError) Error() string { return e.msg }
func (e *syncError) Unwrap() error { return e.err }

func rateLimited(err error, d time.Duration) *syncError {
	d = max(d, 5*time.Second)
	return &syncError{err: err, msg: fmt.Sprintf("RedAmon rate limit reached, the sync goes on in %s.", human(d)), retry: d, rateLimited: true}
}

// redamonError explains a RedAmon failure that stops the sync
func (s *Syncer) redamonError(err error) *syncError {
	var tool *mcp.ToolError
	var rpc *mcp.RPCError
	var h *mcp.HTTPError
	switch {
	case errors.As(err, &h) && h.Status == 401:
		// repeated 401s get the client banned by the fail2ban jail of RedAmon deployments: slow down
		return &syncError{err: err, retry: s.cfg.PollIdle, msg: fmt.Sprintf("RedAmon refused the token (HTTP 401): "+
			"check REDAMON_TOKEN, it may be revoked or expired. Next try in %s.", human(s.cfg.PollIdle))}
	case errors.As(err, &h) && h.Status == 403:
		return &syncError{err: err, retry: s.cfg.PollIdle, msg: fmt.Sprintf("RedAmon refused the request (HTTP 403): its edge gate "+
			"may block bearer requests (MCP_EDGE_ALLOW_BEARER, MCP_CLIENT_CIDRS on the RedAmon side). Next try in %s.", human(s.cfg.PollIdle))}
	case errors.As(err, &tool) && strings.Contains(tool.Message, "missing the required scope"):
		return &syncError{err: err, retry: s.cfg.PollIdle,
			msg: "RedAmon: " + tool.Message + ". The token needs recon:read and graph:cypher."}
	case errors.As(err, &h) && h.Status == 404:
		return &syncError{err: err, retry: s.cfg.PollIdle, msg: fmt.Sprintf("RedAmon: %v. Check REDAMON_URL "+
			"(the MCP endpoint is /api/mcp-server) and that the MCP server is enabled on RedAmon.", err)}
	case errors.As(err, &tool), errors.As(err, &rpc), errors.As(err, &h):
		return &syncError{err: err, msg: "RedAmon: " + err.Error()}
	}
	return &syncError{err: err, msg: "RedAmon is unreachable: " + err.Error()}
}

// follows reports whether the configuration follows the project
func (s *Syncer) follows(p redamon.Project) bool {
	if len(s.cfg.Projects) == 0 {
		return true
	}
	return slices.ContainsFunc(s.cfg.Projects, func(v string) bool { return v == p.ID || strings.EqualFold(v, p.Name) })
}

// label of the results of a project: no control characters, within the gowitness limit
func (s *Syncer) label(p redamon.Project) string {
	label := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s.cfg.LabelPrefix+p.Label())
	for len(label) > s.maxLabel {
		_, size := utf8.DecodeLastRuneInString(label)
		label = label[:len(label)-size]
	}
	return strings.TrimSpace(label)
}

// refreshEvery is how often the web services are read again even if RedAmon
// did not change, so that gowitness retries and rescans URLs in time
func (s *Syncer) refreshEvery() time.Duration {
	every := s.cfg.RetryAfter // 0: retry at every sync
	if s.cfg.RescanAfter > 0 && s.cfg.RescanAfter < every {
		every = s.cfg.RescanAfter
	}
	return max(every, s.cfg.PollIdle)
}

// sync runs one sync. force reads every project again.
func (s *Syncer) sync(ctx context.Context, force bool) (*outcome, error) {
	out := &outcome{}
	all, err := s.red.Projects(ctx)
	if err != nil {
		if d, ok := mcp.RetryAfter(err); ok {
			return nil, rateLimited(err, d)
		}
		return nil, s.redamonError(err)
	}

	seen := map[string]bool{}
	for _, p := range all {
		if !s.follows(p) {
			continue
		}
		seen[p.ID] = true
		if s.projects[p.ID] == nil {
			s.log.Info("following project", "project", p.Label(), "id", p.ID, "target", p.TargetDomain)
			s.projects[p.ID] = &project{Project: p}
		}
		s.projects[p.ID].Project = p // a renamed project gets its new label
	}
	for id, p := range s.projects {
		if !seen[id] {
			s.log.Info("project no longer visible, not followed anymore", "project", p.Label(), "id", id)
			delete(s.projects, id)
		}
	}
	out.followed = len(s.projects)
	switch {
	case len(all) == 0:
		out.note = "The RedAmon token sees no project."
	case out.followed == 0:
		out.note = "No project matches REDAMON_PROJECTS (" + strings.Join(s.cfg.Projects, ", ") + ")."
	}

	ids := make([]string, 0, len(s.projects))
	for id := range s.projects {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int { return strings.Compare(s.projects[a].Label(), s.projects[b].Label()) })

	for _, id := range ids {
		if err := s.syncProject(ctx, s.projects[id], force, out); err != nil {
			return out, err
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
	}
	return out, nil
}

// syncProject syncs one project. It returns an error only when the whole sync
// must stop; a problem with this project alone becomes a warning.
func (s *Syncer) syncProject(ctx context.Context, p *project, force bool, out *outcome) error {
	name := p.Label()
	warn := func(what string, err error) error {
		if d, ok := mcp.RetryAfter(err); ok {
			return rateLimited(err, d)
		}
		var tool *mcp.ToolError
		if !errors.As(err, &tool) || strings.Contains(tool.Message, "missing the required scope") {
			return s.redamonError(err) // RedAmon itself fails, not this project
		}
		s.log.Warn(what, "project", name, "err", err)
		out.warnings = append(out.warnings, name+": "+tool.Message)
		return nil
	}

	recon, err := s.red.Recon(ctx, p.ID)
	if err != nil {
		// "status unknown" is not "idle": the web services are synced all the same
		if stop := warn("could not read the recon status", err); stop != nil {
			return stop
		}
	} else if recon.Active() {
		out.active = append(out.active, name+": "+recon.Describe())
	}

	fp, err := s.red.Fingerprint(ctx, p.ID)
	if err != nil {
		return warn("could not query the graph", err)
	}
	out.urls += fp.URLs
	stale := time.Since(p.readAt) >= s.refreshEvery()
	if !force && fp == p.fp && !stale {
		s.log.Debug("no change in RedAmon", "project", name, "web_services", fp.URLs)
		return nil
	}

	urls, err := s.red.BaseURLs(ctx, p.ID, maxURLsPerProject)
	if err != nil && urls == nil {
		return warn("could not read the web services", err)
	} else if err != nil {
		s.log.Warn("web services cut", "project", name, "err", err)
		out.warnings = append(out.warnings, name+": "+err.Error())
	}
	sent, scans, err := s.send(ctx, p, urls)
	out.sent += sent
	out.scans += scans
	s.sentTotal += sent
	if err != nil {
		if d, full := gowitness.QueueFull(err); full {
			out.retryAfter = max(out.retryAfter, d, time.Minute)
			out.warnings = append(out.warnings, name+": gowitness has too many scans waiting, the rest is sent at the next sync")
			s.log.Warn("gowitness scan queue full", "project", name, "sent", sent)
			return nil
		}
		return &syncError{err: err, msg: err.Error()}
	}
	p.fp, p.readAt, p.urls = fp, time.Now(), len(urls)
	s.log.Debug("project synced", "project", name, "web_services", len(urls), "sent", sent)
	return nil
}

// send has gowitness capture the URLs it does not know yet
func (s *Syncer) send(ctx context.Context, p *project, urls []string) (sent, scans int, err error) {
	var fresh []string
	for chunk := range slices.Chunk(urls, s.maxFilterURLs) {
		f, err := s.gw.Filter(ctx, chunk, s.cfg.RescanAfter, s.cfg.RetryAfter)
		if err != nil {
			return 0, 0, err
		}
		fresh = append(fresh, f.New...)
		if len(f.Invalid) > 0 {
			s.log.Debug("URLs gowitness cannot capture", "project", p.Label(), "urls", f.Invalid)
		}
	}
	if len(fresh) == 0 {
		return 0, 0, nil
	}
	opts := gowitness.ScanOptions{
		Threads: s.cfg.Scan.Threads, Timeout: s.cfg.Scan.Timeout, Delay: s.cfg.Scan.Delay,
		UserAgent: s.cfg.Scan.UserAgent, Proxy: s.cfg.Scan.Proxy,
	}
	label := s.label(p.Project)
	for chunk := range slices.Chunk(fresh, s.maxScanURLs) {
		scan, err := s.gw.StartScan(ctx, chunk, label, opts)
		if err != nil {
			return sent, scans, err
		}
		sent += len(chunk)
		scans++
		s.log.Info("scan started", "project", p.Label(), "scan", scan.ID, "urls", len(chunk), "label", label)
	}
	return sent, scans, nil
}

// interval is the delay until the next sync
func (s *Syncer) interval(out *outcome) time.Duration {
	wait := s.cfg.PollIdle
	if len(out.active) > 0 {
		wait = s.cfg.PollActive
	}
	if out.retryAfter > 0 {
		wait = min(wait, max(out.retryAfter, 5*time.Second)) // come back to finish the sync
	}
	return wait
}

// status describes the outcome for the Integrations tab
func (s *Syncer) status(ctx context.Context, out *outcome, next time.Duration) gowitness.Status {
	var msg []string
	switch {
	case out.note != "":
		msg = append(msg, out.note)
	case len(out.active) > 0:
		msg = append(msg, "Recon running on "+strings.Join(out.active, "; ")+".")
	default:
		msg = append(msg, fmt.Sprintf("Watching %d project(s), no recon running.", out.followed))
	}
	if out.sent > 0 {
		msg = append(msg, fmt.Sprintf("%d new URL(s) sent in %d scan(s).", out.sent, out.scans))
	}
	if len(out.warnings) > 0 {
		warnings := make([]string, len(out.warnings))
		for i, w := range out.warnings {
			warnings[i] = strings.TrimRight(w, ".")
		}
		msg = append(msg, "Warning: "+strings.Join(warnings, "; ")+".")
	}

	state, running := "idle", 0
	if scans, err := s.gw.Scans(ctx); err == nil {
		for _, sc := range scans {
			if sc.Status != "done" {
				running++
			}
		}
	}
	if running > 0 {
		state = "scanning"
	}
	s.scanning = running
	s.lastStats = gowitness.Stats{
		{Name: "projects", Value: out.followed},
		{Name: "recon_running", Value: len(out.active)},
		{Name: "web_services", Value: out.urls},
		{Name: "sent_last_sync", Value: out.sent},
		{Name: "sent_since_start", Value: s.sentTotal},
		{Name: "scans_in_progress", Value: running},
		{Name: "next_sync", Value: "within " + human(next)},
	}
	return gowitness.Status{
		Version: "gowitness-redamon " + s.version, State: state, Message: cut(strings.Join(msg, " "), maxMessage),
		LastSyncAt: s.lastSync, Stats: s.lastStats,
	}
}

// report sends a status, logging a failure only
func (s *Syncer) report(ctx context.Context, st gowitness.Status) {
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	if err := s.gw.ReportStatus(ctx, st); err != nil {
		s.log.Warn("could not report the status to gowitness", "err", err)
	}
}

func (s *Syncer) simpleStatus(state, message string) gowitness.Status {
	return gowitness.Status{Version: "gowitness-redamon " + s.version, State: state, Message: cut(message, maxMessage),
		LastSyncAt: s.lastSync, Stats: s.lastStats}
}

// setLimits adopts the limits of the gowitness server
func (s *Syncer) setLimits(id *gowitness.Identity) {
	if id.Limits.MaxURLsPerScan > 0 {
		s.maxScanURLs = id.Limits.MaxURLsPerScan
	}
	if id.Limits.MaxFilterURLs > 0 {
		s.maxFilterURLs = id.Limits.MaxFilterURLs
	}
	if id.Limits.MaxLabelLength > 0 {
		s.maxLabel = id.Limits.MaxLabelLength
	}
	if id.Limits.MaxWaitSeconds > 0 {
		s.maxWait = min(s.maxWait, time.Duration(id.Limits.MaxWaitSeconds)*time.Second)
	}
}

// connect waits until gowitness accepts the key and reads its limits
func (s *Syncer) connect(ctx context.Context) error {
	delay := 5 * time.Second
	for {
		id, err := s.gw.Whoami(ctx)
		if err == nil {
			s.setLimits(id)
			s.log.Info("connected to gowitness", "integration", id.Name, "gowitness", id.GowitnessVersion)
			return nil
		}
		if gowitness.Unauthorized(err) {
			s.log.Error("gowitness refused the integration key: check GOWITNESS_KEY, the key may have been replaced or the integration deleted", "next_try", delay)
		} else {
			s.log.Warn("gowitness is unreachable", "err", err, "next_try", delay)
		}
		if !sleep(ctx, delay) {
			return ctx.Err()
		}
		delay = min(delay*2, 5*time.Minute)
	}
}

// listen waits for "Sync now" requests, for as long as ctx lives
func (s *Syncer) listen(ctx context.Context) {
	delay, failing := time.Second, ""
	for ctx.Err() == nil {
		sync, err := s.gw.Wait(ctx, s.maxWait)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if err.Error() != failing {
				s.log.Warn("waiting for Sync now requests failed, retrying", "err", err)
				failing = err.Error()
			}
			if !sleep(ctx, delay) {
				return
			}
			delay = min(delay*2, 2*time.Minute)
			continue
		}
		if failing != "" {
			s.log.Info("waiting for Sync now requests again")
			delay, failing = time.Second, ""
		}
		if sync {
			select {
			case s.syncNow <- struct{}{}:
			default: // a sync is already requested
			}
		}
	}
}

// Run syncs until ctx ends
func (s *Syncer) Run(ctx context.Context) error {
	s.log.Info("starting", "version", s.version, "gowitness", s.cfg.GowitnessURL, "redamon", s.cfg.RedAmonURL,
		"poll_idle", s.cfg.PollIdle, "poll_active", s.cfg.PollActive)
	if err := s.connect(ctx); err != nil {
		return nil // stopped before gowitness answered
	}
	s.report(ctx, s.simpleStatus("starting", "Connecting to RedAmon."))
	go s.listen(ctx)

	force, reason, failures := false, "start", 0
	for {
		s.log.Info("sync", "reason", reason)
		s.report(ctx, s.simpleStatus("syncing", syncMessage(reason)))
		out, err := s.sync(ctx, force)
		if ctx.Err() != nil {
			break
		}

		var next time.Duration
		var se *syncError
		switch {
		case errors.As(err, &se) && se.rateLimited:
			next = se.retry
			s.log.Warn("RedAmon rate limit reached", "next_try", next)
			s.report(ctx, s.simpleStatus("idle", se.msg))
		case err != nil:
			failures++
			next = min(30*time.Second<<min(failures-1, 6), s.cfg.PollIdle)
			if se != nil && se.retry > 0 {
				next = se.retry
			}
			s.log.Error("sync failed", "err", err, "next_try", next)
			s.report(ctx, s.simpleStatus("error", err.Error()))
		default:
			failures = 0
			now := time.Now().UTC()
			s.lastSync, s.lastOut = &now, out
			next = s.interval(out)
			s.log.Info("sync done", "projects", out.followed, "recon_running", len(out.active),
				"web_services", out.urls, "sent", out.sent, "next", next)
			s.report(ctx, s.status(ctx, out, next))
		}

		if err != nil {
			s.scanning = 0
		}
		force, reason = false, s.wait(ctx, next)
		if ctx.Err() != nil {
			break
		}
		if reason == "Sync now" {
			force = true
		}
	}

	// the stop is reported with a fresh context: ctx is already canceled
	stop, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()
	s.report(stop, s.simpleStatus("stopped", "Stopped."))
	s.log.Info("stopped")
	return nil
}

// wait waits for the next sync and tells why it comes: "schedule" or "Sync
// now". While scans of the integration run, their progress is reported.
func (s *Syncer) wait(ctx context.Context, next time.Duration) string {
	deadline := time.Now().Add(next)
	timer := time.NewTimer(next)
	defer timer.Stop()
	for {
		var progress <-chan time.Time
		if s.scanning > 0 && s.lastOut != nil {
			progress = time.After(scanProgressEvery)
		}
		select {
		case <-ctx.Done():
			return ""
		case <-timer.C:
			return "schedule"
		case <-s.syncNow:
			return "Sync now"
		case <-progress:
			before := s.scanning
			st := s.status(ctx, s.lastOut, time.Until(deadline))
			if s.scanning != before {
				s.report(ctx, st)
			}
		}
	}
}

func syncMessage(reason string) string {
	switch reason {
	case "Sync now":
		return "Sync requested from gowitness, reading RedAmon."
	case "start":
		return "First sync since the start, reading RedAmon."
	}
	return "Reading RedAmon."
}

// Once runs a single sync and reports it
func (s *Syncer) Once(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	id, err := s.gw.Whoami(ctx)
	if err != nil {
		return err
	}
	s.setLimits(id)
	out, err := s.sync(ctx, true)
	if err != nil {
		s.report(ctx, s.simpleStatus("error", err.Error()))
		return err
	}
	now := time.Now().UTC()
	s.lastSync = &now
	st := s.status(ctx, out, s.interval(out))
	st.Stats = st.Stats[:len(st.Stats)-1] // no next sync
	s.report(ctx, st)
	fmt.Println(st.Message)
	return nil
}

// sleep waits d, false if ctx ended first
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// human writes a duration for people: 45 s, 2 min, 1 h 30 min
func human(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		if d%time.Minute == 0 {
			return fmt.Sprintf("%d min", int(d.Minutes()))
		}
		return fmt.Sprintf("%d min %d s", int(d.Minutes()), int(d.Seconds())%60)
	}
	h, m := int(d.Hours()), int(d.Minutes())%60
	if m == 0 {
		return fmt.Sprintf("%d h", h)
	}
	return fmt.Sprintf("%d h %d min", h, m)
}

func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
