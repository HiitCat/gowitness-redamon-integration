// Package redamon reads RedAmon through its MCP server: the projects, the
// state of their recon, and the web services (BaseURL nodes) of their graph.
// It only uses read tools: list_projects, get_recon_status and query_graph.
package redamon

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/HiitCat/gowitness-redamon-integration/internal/mcp"
)

const (
	// one row: the number of web services and their last update, a cheap way
	// to know whether the list changed since the previous sync
	fingerprintQuery = "MATCH (b:BaseURL) RETURN count(b) AS urls, toString(max(b.updated_at)) AS updated"
	// one page of web services; BaseURL.url is scheme://host[:port]
	pageQuery = "MATCH (b:BaseURL) WHERE b.url IS NOT NULL RETURN DISTINCT b.url AS url ORDER BY url SKIP %d LIMIT %d"
	pageSize  = 1000 // the default record cap of RedAmon graph queries
)

// Client wraps the MCP client
type Client struct {
	mcp *mcp.Client
}

// New returns a RedAmon client
func New(c *mcp.Client) *Client { return &Client{mcp: c} }

// Server initializes the MCP session and describes the server
func (c *Client) Server(ctx context.Context) (mcp.ServerInfo, error) { return c.mcp.Initialize(ctx) }

// Project is a RedAmon project, as list_projects describes it
type Project struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	TargetDomain string `json:"targetDomain"`
}

// Label is how the project is named in logs and labels
func (p Project) Label() string {
	if p.Name != "" {
		return p.Name
	}
	return p.ID
}

// Projects lists the projects the token can read
func (c *Client) Projects(ctx context.Context) ([]Project, error) {
	var out struct {
		Projects []Project `json:"projects"`
	}
	if err := c.mcp.CallTool(ctx, "list_projects", nil, &out); err != nil {
		return nil, err
	}
	return out.Projects, nil
}

// Recon is the answer of get_recon_status
type Recon struct {
	Status       string   `json:"status"`
	CurrentPhase optText  `json:"currentPhase"`
	PhaseNumber  optInt   `json:"phaseNumber"`
	TotalPhases  optInt   `json:"totalPhases"`
	GroupNumber  optInt   `json:"groupNumber"`
	TotalGroups  optInt   `json:"totalGroups"`
	Failed       bool     `json:"failed"`
	LastRun      *LastRun `json:"lastRun"`
}

// LastRun is the last full recon of a project
type LastRun struct {
	Status     string  `json:"status"`
	Completed  bool    `json:"completed"`
	StartedAt  optText `json:"startedAt"`
	FinishedAt optText `json:"finishedAt"`
	NodeCount  optInt  `json:"nodeCount"`
}

// Active reports a recon that runs, or may run again soon
func (r *Recon) Active() bool {
	switch r.Status {
	case "starting", "running", "paused", "stopping":
		return true
	}
	return false
}

// Describe is a short human description, e.g. "running, phase 4/7 (http_probe)"
func (r *Recon) Describe() string {
	s := r.Status
	if r.Active() && r.PhaseNumber > 0 {
		s += ", phase " + strconv.Itoa(int(r.PhaseNumber))
		if r.TotalPhases > 0 {
			s += "/" + strconv.Itoa(int(r.TotalPhases))
		}
		if r.CurrentPhase != "" {
			s += " (" + string(r.CurrentPhase) + ")"
		}
		if r.TotalGroups > 1 {
			s += fmt.Sprintf(", group %d/%d", r.GroupNumber, r.TotalGroups)
		}
	}
	return s
}

// Recon reads the recon state of a project
func (c *Client) Recon(ctx context.Context, projectID string) (*Recon, error) {
	var out Recon
	if err := c.mcp.CallTool(ctx, "get_recon_status", map[string]any{"projectId": projectID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

type graphResult struct {
	Records   []map[string]any `json:"records"`
	Truncated bool             `json:"truncated"`
}

func (c *Client) cypher(ctx context.Context, projectID, query string) (*graphResult, error) {
	var out graphResult
	err := c.mcp.CallTool(ctx, "query_graph", map[string]any{"projectId": projectID, "cypher": query}, &out)
	return &out, err
}

// Fingerprint changes when web services are added, removed or updated
type Fingerprint struct {
	URLs    int
	Updated string
}

// Fingerprint reads the fingerprint of the web services of a project
func (c *Client) Fingerprint(ctx context.Context, projectID string) (Fingerprint, error) {
	res, err := c.cypher(ctx, projectID, fingerprintQuery)
	if err != nil || len(res.Records) == 0 {
		return Fingerprint{}, err
	}
	rec := res.Records[0]
	fp := Fingerprint{}
	if n, ok := rec["urls"].(float64); ok {
		fp.URLs = int(n)
	}
	if s, ok := rec["updated"].(string); ok {
		fp.Updated = s
	}
	return fp, nil
}

// BaseURLs lists the web services of a project, at most limit
func (c *Client) BaseURLs(ctx context.Context, projectID string, limit int) ([]string, error) {
	var urls []string
	for skip := 0; ; {
		res, err := c.cypher(ctx, projectID, fmt.Sprintf(pageQuery, skip, pageSize))
		if err != nil {
			return nil, err
		}
		for _, rec := range res.Records {
			if u, ok := rec["url"].(string); ok && u != "" {
				urls = append(urls, u)
			}
		}
		// a server with a lower record cap answers fewer rows, flagged truncated
		skip += len(res.Records)
		if len(res.Records) == 0 || (len(res.Records) < pageSize && !res.Truncated) {
			return urls, nil
		}
		if len(urls) >= limit {
			return urls[:limit], fmt.Errorf("more than %d web services, only the first %d are read", limit, limit)
		}
	}
}

// optInt reads a number, a numeric string or null
type optInt int

func (n *optInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		*n = 0
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		*n = 0 // not a number: unknown, never an error for the whole answer
		return nil
	}
	*n = optInt(f)
	return nil
}

// optText reads a string, any other value as its JSON text, or null
type optText string

func (t *optText) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*t = optText(s)
		return nil
	}
	if string(b) == "null" {
		*t = ""
	} else {
		*t = optText(b)
	}
	return nil
}
