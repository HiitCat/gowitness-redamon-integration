// Package config reads the configuration from the environment and an optional
// .env file. Variables already set in the environment win over the file.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// TLS configures the verification of a server certificate
type TLS struct {
	CAFile   string // extra PEM certificates to trust, e.g. a self-signed RedAmon
	Insecure bool   // skip the verification (tests only)
}

// Scan holds the gowitness browser options of the scans; zero values keep the
// gowitness defaults
type Scan struct {
	Threads   int
	Timeout   int // seconds
	Delay     int // seconds
	UserAgent string
	Proxy     string
}

// Config is the whole configuration
type Config struct {
	GowitnessURL string // e.g. http://127.0.0.1
	GowitnessKey string // gwint_...
	GowitnessTLS TLS

	RedAmonURL   string // MCP endpoint, e.g. https://redamon.example.com/api/mcp-server
	RedAmonToken string // rdmn_mcp_...
	RedAmonTLS   TLS

	Projects    []string      // names or ids to follow, empty: every project the token sees
	PollIdle    time.Duration // between syncs when no recon is running
	PollActive  time.Duration // between syncs while a recon is running
	LabelPrefix string        // label of the results: prefix + project name
	RescanAfter time.Duration // capture again URLs older than this, 0: never
	RetryAfter  time.Duration // try again URLs that did not answer after this
	Scan        Scan

	LogLevel  slog.Level
	LogFormat string // text or json
}

const (
	gowitnessKeyPrefix = "gwint_"
	redamonTokenPrefix = "rdmn_mcp_"
	redamonMCPPath     = "/api/mcp-server"
)

// Load reads the configuration. envFile is the .env file to read, "" for
// ./.env when it exists. It returns warnings for valid but unusual values.
func Load(envFile string) (*Config, []string, error) {
	fileVars := map[string]string{}
	path, required := envFile, envFile != ""
	if path == "" {
		path = ".env"
	}
	vars, err := readEnvFile(path)
	switch {
	case err == nil:
		fileVars = vars
	case !required && errors.Is(err, os.ErrNotExist):
	default:
		return nil, nil, err
	}
	lookup := func(name string) (string, bool) {
		if v, ok := os.LookupEnv(name); ok {
			return v, true
		}
		v, ok := fileVars[name]
		return v, ok
	}
	return parse(lookup)
}

type parser struct {
	lookup   func(string) (string, bool)
	errs     []string
	warnings []string
}

func (p *parser) fail(format string, a ...any) { p.errs = append(p.errs, fmt.Sprintf(format, a...)) }
func (p *parser) warn(format string, a ...any) {
	p.warnings = append(p.warnings, fmt.Sprintf(format, a...))
}

func (p *parser) str(name, def string) string {
	if v, ok := p.lookup(name); ok {
		return strings.TrimSpace(v)
	}
	return def
}

func (p *parser) required(name, hint string) string {
	v := p.str(name, "")
	if v == "" {
		p.fail("%s is required: %s", name, hint)
	}
	return v
}

func (p *parser) boolean(name string) bool {
	v := p.str(name, "")
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		p.fail("%s: true or false, not %q", name, v)
	}
	return b
}

func (p *parser) integer(name string, lo, hi int) int {
	v := p.str(name, "")
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		p.fail("%s: a number from %d to %d, not %q", name, lo, hi, v)
	}
	return n
}

// duration accepts Go durations (90s, 30m, 1h30m) and days (7d)
func (p *parser) duration(name string, def time.Duration) time.Duration {
	v := p.str(name, "")
	if v == "" {
		return def
	}
	if days, ok := strings.CutSuffix(v, "d"); ok {
		if n, err := strconv.ParseFloat(days, 64); err == nil && n >= 0 {
			return time.Duration(n * 24 * float64(time.Hour))
		}
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		p.fail("%s: a duration such as 90s, 30m, 2h or 7d, not %q", name, v)
	}
	return d
}

// endpoint checks an http(s) URL and drops its trailing slash
func (p *parser) endpoint(name, raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		p.fail("%s: a full http:// or https:// URL, not %q", name, raw)
		return ""
	}
	if u.User != nil {
		p.fail("%s: credentials in the URL are not supported", name)
	}
	u.RawQuery, u.Fragment = "", ""
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String()
}

func (p *parser) tls(prefix string) TLS {
	t := TLS{CAFile: p.str(prefix+"_CA_FILE", ""), Insecure: p.boolean(prefix + "_TLS_INSECURE")}
	if t.CAFile != "" {
		if _, err := os.Stat(t.CAFile); err != nil {
			p.fail("%s_CA_FILE: %v", prefix, err)
		}
	}
	if t.Insecure {
		p.warn("%s_TLS_INSECURE is on: the certificate of the server is not checked, use %s_CA_FILE instead", prefix, prefix)
	}
	return t
}

func parse(lookup func(string) (string, bool)) (*Config, []string, error) {
	p := &parser{lookup: lookup}
	c := &Config{}

	c.GowitnessURL = p.endpoint("GOWITNESS_URL", p.required("GOWITNESS_URL", "the address of the gowitness server, e.g. http://127.0.0.1"))
	c.GowitnessKey = p.required("GOWITNESS_KEY", "create an integration in gowitness, Integrations tab, and copy its key")
	if c.GowitnessKey != "" && !strings.HasPrefix(c.GowitnessKey, gowitnessKeyPrefix) {
		p.fail("GOWITNESS_KEY: an integration key starts with %q; API (gw_) and MCP (gwmcp_) keys do not work here", gowitnessKeyPrefix)
	}
	c.GowitnessTLS = p.tls("GOWITNESS")

	c.RedAmonURL = p.endpoint("REDAMON_URL", p.required("REDAMON_URL", "the RedAmon address, e.g. https://redamon.example.com"))
	if u, err := url.Parse(c.RedAmonURL); err == nil && c.RedAmonURL != "" && u.Path == "" {
		c.RedAmonURL += redamonMCPPath // the address of RedAmon given, not its MCP endpoint
	}
	c.RedAmonToken = p.required("REDAMON_TOKEN", "create one in RedAmon, Global Settings > MCP Server > New token, with recon:read and graph:cypher")
	if c.RedAmonToken != "" && !strings.HasPrefix(c.RedAmonToken, redamonTokenPrefix) {
		p.fail("REDAMON_TOKEN: a RedAmon MCP token starts with %q", redamonTokenPrefix)
	}
	c.RedAmonTLS = p.tls("REDAMON")
	if strings.HasPrefix(c.RedAmonURL, "http://") {
		p.warn("REDAMON_URL is plain http: the token crosses the network in clear text")
	}

	for _, v := range strings.Split(p.str("REDAMON_PROJECTS", ""), ",") {
		if v = strings.TrimSpace(v); v != "" {
			c.Projects = append(c.Projects, v)
		}
	}

	c.PollIdle = p.duration("POLL_IDLE", 30*time.Minute)
	c.PollActive = p.duration("POLL_ACTIVE", 2*time.Minute)
	switch {
	case c.PollActive < time.Second || c.PollIdle < time.Second:
		p.fail("POLL_IDLE and POLL_ACTIVE: 1s at least")
	case c.PollActive > c.PollIdle:
		p.fail("POLL_ACTIVE (%s) must not be longer than POLL_IDLE (%s)", c.PollActive, c.PollIdle)
	case c.PollActive < 30*time.Second:
		p.warn("POLL_ACTIVE is %s: below 30s, the syncs mostly spend the RedAmon rate limits", c.PollActive)
	}

	c.LabelPrefix = p.str("LABEL_PREFIX", "redamon:")
	if len(c.LabelPrefix) > 64 {
		p.fail("LABEL_PREFIX: 64 characters at most")
	}
	c.RescanAfter = p.duration("RESCAN_AFTER", 0)
	c.RetryAfter = p.duration("RETRY_AFTER", 24*time.Hour)

	c.Scan = Scan{
		Threads:   p.integer("SCAN_THREADS", 1, 20),
		Timeout:   p.integer("SCAN_TIMEOUT", 1, 600),
		Delay:     p.integer("SCAN_DELAY", 1, 300),
		UserAgent: p.str("SCAN_USER_AGENT", ""),
		Proxy:     p.str("SCAN_PROXY", ""),
	}
	if c.Scan.Proxy != "" {
		u, err := url.Parse(c.Scan.Proxy)
		if err != nil || u.Host == "" || !slices.Contains([]string{"http", "https", "socks4", "socks5"}, u.Scheme) {
			p.fail("SCAN_PROXY: http://, https://, socks4:// or socks5://host:port, not %q", c.Scan.Proxy)
		}
	}

	switch level := strings.ToLower(p.str("LOG_LEVEL", "info")); level {
	case "debug":
		c.LogLevel = slog.LevelDebug
	case "info":
		c.LogLevel = slog.LevelInfo
	case "warn", "warning":
		c.LogLevel = slog.LevelWarn
	case "error":
		c.LogLevel = slog.LevelError
	default:
		p.fail("LOG_LEVEL: debug, info, warn or error, not %q", level)
	}
	c.LogFormat = strings.ToLower(p.str("LOG_FORMAT", "text"))
	if c.LogFormat != "text" && c.LogFormat != "json" {
		p.fail("LOG_FORMAT: text or json, not %q", c.LogFormat)
	}

	if len(p.errs) > 0 {
		return nil, nil, errors.New(strings.Join(p.errs, "\n"))
	}
	return c, p.warnings, nil
}

// readEnvFile reads KEY=VALUE lines. Blank lines and lines starting with # are
// skipped, "export " is allowed, and a value can be quoted with ' or ".
func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	vars := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if n == 1 {
			line = strings.TrimPrefix(line, "\ufeff") // BOM of files saved on Windows
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" || strings.ContainsAny(key, " \t") {
			return nil, fmt.Errorf("%s:%d: expected KEY=VALUE", path, n)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		} else if i := strings.Index(value, " #"); i >= 0 {
			value = strings.TrimSpace(value[:i]) // comment after an unquoted value
		}
		vars[key] = value
	}
	return vars, sc.Err()
}
