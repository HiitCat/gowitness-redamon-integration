# gowitness-redamon-integration

Captures with [gowitness](https://github.com/HiitCat/gowitness) the web services that [RedAmon](https://www.redamon.org) finds, as its recons find them.

RedAmon maps an attack surface but takes no screenshots. This small service watches the RedAmon projects, sends every new web service to gowitness, and gowitness captures it with Chrome, labelled with the project name. The screenshots, titles, technologies and headers are then in gowitness: its web interface, its API, and its MCP server (which RedAmon's agent can use as a tool plugin).

```text
RedAmon recon ──► BaseURL nodes, one per web service
                        │  MCP, read-only: list_projects, get_recon_status, query_graph
                        ▼
              gowitness-redamon ──── new URLs, label redamon:<project> ────► gowitness ──► Chrome
                        ▲                                                       │
                        └──────────────── "Sync now", long poll ────────────────┘
```

- **Adaptive polling**: every 2 minutes while a recon runs on a followed project, every 30 minutes otherwise, and at once when you click **Sync now** in gowitness.
- **Cheap**: a sync costs one `get_recon_status` and one small count query per project. The web services are only read again when that count changed.
- **Only what is new**: gowitness says which URLs it already has, the others are scanned. A web service that did not answer is tried again a day later, not at every sync.
- **Read-only on RedAmon**: three read tools of its MCP server (`list_projects`, `get_recon_status`, `query_graph`). It never starts, stops or changes anything there.
- **No dependencies**: one static Go binary, systemd or Docker.

## requirements

- **gowitness**: the fork [HiitCat/gowitness](https://github.com/HiitCat/gowitness), which has the **Integrations** tab, with Chrome or Chromium on its server.
- **RedAmon** with its MCP server enabled (`MCP_SERVER_ENABLED=true`, the default of `redamon.sh install`), reachable from where this service runs.
- **Go 1.24+** to build it, or Docker.

## setup

1. **gowitness**: open the **Integrations** tab, add an integration named `redamon`, and copy the configuration block it shows (`GOWITNESS_URL` and `GOWITNESS_KEY`).
2. **RedAmon**: **Global Settings > MCP Server > New token**, with the permissions **`recon:read`** and **`graph:cypher`**, nothing else. To limit what gowitness may visit, restrict the token to some projects there, or use `REDAMON_PROJECTS` below.
3. **Build**:

   ```text
   git clone https://github.com/HiitCat/gowitness-redamon-integration.git
   cd gowitness-redamon-integration
   go build -o gowitness-redamon .
   ```

   From Windows for a Linux server: `$env:GOOS="linux"; $env:GOARCH="amd64"; go build -o gowitness-redamon .` in PowerShell.
4. **Configure**: copy `.env.example` to `.env` and fill in at least `GOWITNESS_URL`, `GOWITNESS_KEY`, `REDAMON_URL` and `REDAMON_TOKEN`.
5. **Check**: `./gowitness-redamon -check` tests both connections, the token permissions and the projects it would follow, without scanning anything:

   ```text
   ok   gowitness http://127.0.0.1: integration "redamon", gowitness 3.2.2
   ok   RedAmon https://redamon.example.com/api/mcp-server: MCP server redamon 8.0.6, protocol 2025-06-18
   ok   2 project(s) visible to the token, 2 followed
        -> acme-corp (cmj1...) acme.com
        -> northwind (cmj4...) northwind.io
   ok   get_recon_status on acme-corp: idle
   ok   query_graph on acme-corp: 312 web service(s), results labelled "redamon:acme-corp"
   ```

6. **Run** it as a service, below. The integration card in gowitness turns online.

### systemd

On the gowitness host, for example:

```text
sudo install -m 0755 gowitness-redamon /usr/local/bin/
sudo install -d -m 0750 /etc/gowitness-redamon
sudo install -m 0600 .env /etc/gowitness-redamon/env
sudo install -m 0644 deploy/gowitness-redamon.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now gowitness-redamon
journalctl -u gowitness-redamon -f
```

The unit runs with a throwaway user and a read-only system (`DynamicUser`, `ProtectSystem=strict`...). To check the installed configuration: `sudo gowitness-redamon -env-file /etc/gowitness-redamon/env -check`.

### Docker

```text
docker compose up -d --build
docker compose logs -f
```

`docker-compose.yml` reads `.env` and uses the host network, so that `127.0.0.1` is the host and RedAmon is reached through the VPN of the host, if any.

## configuration

Environment variables, or a `.env` file in the working directory (`-env-file` for another path). Variables of the environment win over the file.

| variable | default | |
|---|---|---|
| `GOWITNESS_URL` | | Address of the gowitness report server, e.g. `http://127.0.0.1`. |
| `GOWITNESS_KEY` | | Key of the integration, `gwint_...`. |
| `REDAMON_URL` | | Address of RedAmon, e.g. `https://redamon.example.com`. Its MCP endpoint, `/api/mcp-server`, is added when the URL has no path. |
| `REDAMON_TOKEN` | | MCP token of RedAmon, `rdmn_mcp_...`, with `recon:read` and `graph:cypher`. |
| `REDAMON_PROJECTS` | all | Projects to follow, names or ids separated by commas. |
| `POLL_ACTIVE` | `2m` | Delay between syncs while a recon runs on a followed project. |
| `POLL_IDLE` | `30m` | Delay between syncs otherwise. |
| `LABEL_PREFIX` | `redamon:` | Label of the results: this prefix and the project name. |
| `RESCAN_AFTER` | `0` | Capture again the pages older than this, `0` never. E.g. `7d`. |
| `RETRY_AFTER` | `24h` | Try again the web services that did not answer after this. |
| `SCAN_THREADS` `SCAN_TIMEOUT` `SCAN_DELAY` `SCAN_USER_AGENT` `SCAN_PROXY` | gowitness defaults | Browser options of the scans: pages at once (1 to 20), timeout and delay in seconds, user agent, proxy (`http://`, `socks5://`...). |
| `REDAMON_CA_FILE` `GOWITNESS_CA_FILE` | | A PEM certificate to trust on top of the system ones, e.g. a self-signed RedAmon. |
| `REDAMON_TLS_INSECURE` `GOWITNESS_TLS_INSECURE` | `false` | Skip the certificate check. Tests only. |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `LOG_FORMAT` | `text` | `text` or `json`, on stderr. |

Durations take `s`, `m`, `h` and `d`: `90s`, `30m`, `2h`, `7d`. `HTTPS_PROXY` and `NO_PROXY` are followed.

Flags: `-check` tests the configuration and exits, `-once` runs a single sync and exits (for cron), `-env-file`, `-version`.

## how it works

**What is captured.** Every `BaseURL` node of the graph of a project: one per web service (`scheme://host:port`), which RedAmon's HTTP probe writes. gowitness captures its home page.

**A sync.** `list_projects`, then for each followed project `get_recon_status` and a count of its web services with their last update. When that changed since the last sync, or on **Sync now**, or once a day so that unreachable services get retried (`RETRY_AFTER`), the list is read again, page by page, and sent to gowitness, which keeps the new ones. They are scanned with the label `redamon:<project>`.

**When.** A recon that is starting, running, paused or stopping makes the next sync come after `POLL_ACTIVE`, otherwise after `POLL_IDLE`. When a recon ends, the next sync reads its last web services, then the polling slows down. **Sync now** in gowitness starts a sync at once, through a long poll that this service keeps open.

**The integration card** in gowitness shows the state (`Idle`, `Syncing`, `Scanning` while its scans run, `Error`), a message such as *Recon running on acme-corp: running, phase 4/7 (http_probe). 12 new URL(s) sent in 1 scan(s).*, and counters: projects, recons running, web services in RedAmon, URLs sent at the last sync and since the start, scans in progress, next sync.

**Errors.** A project that fails (status unknown, removed project) is a warning, the others are synced. RedAmon unreachable: retries after 30 s, then longer. Rate limit: it waits the time RedAmon asks for. A refused token (HTTP 401) is retried only every `POLL_IDLE`: RedAmon deployments ban clients that repeat 401s (fail2ban jail `redamon-mcp-auth`). gowitness unreachable: it waits and reconnects.

## good to know

- **gowitness browses from its own server**, not from RedAmon. A web service that RedAmon reached may be out of reach of gowitness, and the other way round: check that both see the same networks, and that the targets are in scope.
- **The first sync sends everything already found** in the followed projects. Use `REDAMON_PROJECTS`, or the project restriction of the token, to start with fewer.
- **Cost on RedAmon**: about two read calls per project per sync, well under the default limit of 120 per minute and per token, plus one call per 1000 web services when they are read.
- **Self-signed RedAmon**: set `REDAMON_CA_FILE` to its certificate. Behind the nginx of a RedAmon deploy, the endpoint must be reachable with a bearer token: in `GATE_MODE=basic_auth` set `MCP_EDGE_ALLOW_BEARER=true`, and let the source address through with `MCP_CLIENT_CIDRS` (see *Behind nginx* in RedAmon's `README.MCP.SERVER.md`).
- **In Docker with a VPN** (NetBird...), names of the VPN may not resolve inside containers: use the host network, as `docker-compose.yml` does, or an IP address.
- **RedAmon's agent does not see images**: it keeps only the text of tool results. To let it use the screenshots, add the gowitness MCP server as an MCP tool plugin in RedAmon: it reads titles, technologies and headers, and the operator opens the screenshots in gowitness.

## troubleshooting

| message | what to do |
|---|---|
| `invalid configuration` | Every problem is listed: fix the variables. Exit code 2. |
| `gowitness refused the integration key` | The key was replaced or the integration deleted: copy the current key from the Integrations tab. |
| `no integration API here` | `GOWITNESS_URL` is not the gowitness fork with integrations, or not its address. |
| `RedAmon refused the token (HTTP 401)` | Revoked, expired or mistyped token. |
| `RedAmon refused the request (HTTP 403)` | The edge gate of RedAmon (nginx, basic auth) blocks bearer requests: see *good to know*. |
| `... HTTP 404 ... Check REDAMON_URL` | Wrong endpoint, or the MCP server of RedAmon is disabled. |
| `This token is missing the required scope: graph:cypher` | Create a token with `recon:read` and `graph:cypher`. |
| `RedAmon rate limit reached` | Not an error: the sync goes on when RedAmon allows it. Lower the frequency, or use another token for other tools. |
| `Scan status is unknown` | RedAmon's recon orchestrator is down. The web services are synced anyway, at the idle pace. |
| `x509: certificate signed by unknown authority` | Set `REDAMON_CA_FILE` or `GOWITNESS_CA_FILE`. |
| scans store nothing | Chrome is missing on the gowitness server, or the targets are not reachable from it. |

`LOG_LEVEL=debug` logs every sync decision.

## development

```text
main.go               flags, configuration, signals
internal/config       environment and .env
internal/mcp          minimal MCP client: Streamable HTTP, JSON and SSE answers, sessions
internal/redamon      the three RedAmon tools and the Cypher queries
internal/gowitness    the gowitness integration API
internal/syncer       the loop: adaptive polling, Sync now, status reports, -check and -once
deploy/               systemd unit
```

`go vet ./...`, and `go build -ldflags "-X main.version=1.2.3"` to set the version. The two Cypher queries pass RedAmon's own guards (`scope_query`, read-only and display-only checks of `graph_db/`): keep any new query that way, with an explicit label on every node pattern.

The integration API of gowitness is documented in [INTEGRATIONS.md](https://github.com/HiitCat/gowitness/blob/master/INTEGRATIONS.md) of the fork.
