package syncer

import (
	"context"
	"fmt"
	"io"
	"time"
)

// Check tests the configuration against both servers without starting any
// scan, and writes what it found to w. It returns false if something fails.
func (s *Syncer) Check(ctx context.Context, w io.Writer) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ok := true
	line := func(good bool, format string, a ...any) {
		mark := "ok  "
		if !good {
			mark, ok = "FAIL", false
		}
		fmt.Fprintf(w, "%s %s\n", mark, fmt.Sprintf(format, a...))
	}
	info := func(format string, a ...any) { fmt.Fprintf(w, "     %s\n", fmt.Sprintf(format, a...)) }

	id, err := s.gw.Whoami(ctx)
	if err != nil {
		line(false, "gowitness %s: %v", s.cfg.GowitnessURL, err)
	} else {
		line(true, "gowitness %s: integration %q, gowitness %s", s.cfg.GowitnessURL, id.Name, id.GowitnessVersion)
	}

	server, err := s.red.Server(ctx)
	if err != nil {
		line(false, "RedAmon %s: %s", s.cfg.RedAmonURL, s.redamonError(err).msg)
		return false
	}
	line(true, "RedAmon %s: MCP server %s %s, protocol %s", s.cfg.RedAmonURL, server.Name, server.Version, server.ProtocolVersion)

	projects, err := s.red.Projects(ctx)
	if err != nil {
		line(false, "list_projects: %s", s.redamonError(err).msg)
		return false
	}
	followed := 0
	for _, p := range projects {
		if s.follows(p) {
			followed++
		}
	}
	line(followed > 0, "%d project(s) visible to the token, %d followed", len(projects), followed)
	for _, p := range projects {
		mark := "  "
		if s.follows(p) {
			mark = "->"
		}
		info("%s %s (%s) %s", mark, p.Label(), p.ID, p.TargetDomain)
	}

	for _, p := range projects {
		if !s.follows(p) {
			continue
		}
		recon, err := s.red.Recon(ctx, p.ID)
		if err != nil {
			line(false, "get_recon_status on %s: %s", p.Label(), s.redamonError(err).msg)
		} else {
			line(true, "get_recon_status on %s: %s", p.Label(), recon.Describe())
		}
		fp, err := s.red.Fingerprint(ctx, p.ID)
		if err != nil {
			line(false, "query_graph on %s: %s", p.Label(), s.redamonError(err).msg)
		} else {
			line(true, "query_graph on %s: %d web service(s), results labelled %q", p.Label(), fp.URLs, s.label(p))
		}
		break // one project is enough to check the permissions
	}
	return ok
}
