# ghvk

A single binary daemon that keeps GitHub issues and a self hosted Vikunja
kanban board in sync.

GitHub owns the text; Vikunja owns the workflow state. Issues, comments,
labels and assignees flow into Vikunja. Only state flows back: closing a card
or moving it between buckets closes the issue or relabels it. Nothing else is
ever written to GitHub. That asymmetry is deliberate, and it is why the bridge
needs no conflict resolution.

Webhooks are the fast path. A reconciliation pass every fifteen minutes repairs
whatever the webhooks lost.

## Build

Go 1.26 or newer, as `go.mod` requires. Two dependencies, both pure Go, so
every target cross compiles without a C toolchain.

```sh
make build            # ./ghvk for this machine
make check            # go vet and the race enabled test suite
make dist             # static linux/amd64, linux/arm64, linux/riscv64
make image            # container image
```

## Configure

Copy `config.example.yaml` and edit it. Secrets never go in the file: it names
environment variables, and the process exits at startup naming every one that
is missing.

```sh
export GHVK_GITHUB_TOKEN=...          # fine grained PAT, Issues read and write
export GHVK_GH_WEBHOOK_SECRET=...     # openssl rand -hex 32
export GHVK_VIKUNJA_TOKEN=...         # API token of the bridge's Vikunja user
export GHVK_VK_WEBHOOK_SECRET=...

./ghvk -config /etc/ghvk/config.yaml
```

Other flags: `-healthcheck` probes a running instance and exits with its
verdict, `-version` prints the build version.

The bridge needs its own accounts on both sides, not a person's. Its own
writes are recognised by the account that made them, so pointing
`github.bot_login` or `vikunja.bot_username` at a human means that human's real
edits are discarded. The startup log warns when a token does not belong to the
account it is configured as.

Collect these before first start:

- the Vikunja `project_id`. Its kanban view and buckets are created with the
  project; leave `kanban_view_id` empty and the resolved id is logged at startup
- the bucket ids, and the Vikunja label ids you want mapped
- a Vikunja user for the bridge, with write access to that project

`buckets.done.id` must be the view's own done bucket. Vikunja marks a task done
by itself when a card enters that bucket, so a mismatch leaves cards sitting in
the done column while still open. The startup log warns if the two differ.

## Endpoints

| Path | Purpose |
|---|---|
| `POST /gh` | GitHub webhook. The only path that may be exposed publicly |
| `POST /vk` | Vikunja webhook. Internal network only |
| `GET /healthz` | `{"ok":true,"queue":n,"last_reconcile":"..."}` |
| `GET /metrics` | Prometheus text format |

## Deploy

The supported deployment is a container joining the Vikunja compose stack
(`docker-compose.yml`). `deploy/ghvk.service` runs the binary directly on hosts
without Docker.

Three things that will otherwise cost an afternoon:

- **The config file must be readable by uid 65532.** The image runs as
  distroless nonroot. A config at mode 0600 owned by your user makes the
  container exit with `permission denied`. It holds no secrets by design, so
  0644 is correct.
- **`/data` must be writable by uid 65532.** `chown 65532:65532 ghvk-data/`.
- **Vikunja blocks its own webhooks by default.** Since 2.2.2 every outgoing
  request goes through SSRF protection, and the Docker network counts as non
  routable. Without
  `VIKUNJA_OUTGOINGREQUESTS_ALLOWNONROUTABLEIPS=true` the webhooks are dropped
  silently, with nothing in any log.

## GitHub webhook

Repository settings, Webhooks, Add webhook:

- **Payload URL**: `https://your.domain/gh`
- **Content type**: `application/json`
- **Secret**: the value of `GHVK_GH_WEBHOOK_SECRET`
- **Events**: Issues and Issue comments only

The signature is verified over the raw body with a constant time compare, and
`X-GitHub-Delivery` blocks redeliveries for 24 hours.

### Restricting who may reach /gh

`/gh` is the one public path. Allow only GitHub's hook ranges, which change, so
regenerate them periodically:

```sh
curl -s https://api.github.com/meta \
  | jq -r '"<RequireAny>", (.hooks[] | "    Require ip \(.)"), "</RequireAny>"' \
  > /etc/apache2/conf-available/github-hooks-allow.conf
```

Do not proxy `/vk`, `/healthz` or `/metrics`. Mapping only `/gh` before `/`
leaves the rest unreachable from outside.

## Operating

```sh
curl -s localhost:8088/healthz | jq          # queue depth, last reconcile
curl -s localhost:8088/metrics               # counters
docker compose logs -f ghvk | grep -i webhook
```

Logs are JSON on stdout, timestamps UTC. Dropped events are logged at debug
level with the guard that dropped them, which is what you need when a loop is
suspected.

Back up `ghvk-data/` along with the Vikunja volumes. It can be rebuilt from the
markers the bridge writes into both sides, but the rebuild can duplicate work.
