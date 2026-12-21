# standby-bige-ops

<p align="center">
  <a href="https://simondelamarre.github.io/standby-bige-ops/"><img src="https://img.shields.io/badge/D%C3%A9couvrir%20la%20page%20du%20projet-%E2%86%92-3d9e8f?style=for-the-badge" alt="Découvrir la page du projet standby-bige-ops" height="56" /></a>
</p>
<p align="center">
  <a href="https://simondelamarre.github.io/standby-bige-ops/"><strong>simondelamarre.github.io/standby-bige-ops</strong></a> · schéma interactif, économies, sécurité — en français
  <br />
  par <a href="https://bige.dev">bige-ops</a>, l'application gratuite qui conçoit, chiffre, sécurise et déploie ton cloud
</p>

Put a cloud stack to sleep when nobody uses it, and wake it up cleanly on the
next visit.

A tiny guardian VM sits next to the stack, behind the same load balancer. While
the app is up, the load balancer sends every request straight to the app and the
guardian stays out of the way. When the stack sleeps, the guardian becomes the
only healthy backend: the first visit starts the stack again, in the right
order, and every visitor sees a waiting page with the progress of the restart.

```
browser ──► load balancer ──► app VM ──► data VMs        (stack awake)
                         └──► guardian VM ──► cloud API  (stack asleep)
```

- **Out of the request path.** The guardian never proxies live traffic. It
  switches through the load balancer health check: it reports healthy only while
  the app sleeps.
- **Sleeps after real idleness.** The stack goes to sleep only after
  `idle_after` (60 min by default) without any incoming traffic, measured by a
  tiny probe on the app VM. An optional schedule keeps it awake during office
  hours.
- **Wakes on the first visit.** No click needed; later visits show the progress
  instead of starting it again. Only a browser running the waiting page wakes
  the stack: robots, API calls and hidden tabs do not. A start button is
  available as an option.
- **Ordered.** Machines start in waves (databases first, then the app), each
  wave checked by real probes before the next one.
- **Bounded.** Caps on wake-ups per day and awake hours per month limit what
  robots can cost you.
- **Small and auditable.** One static Go binary, standard library only, no
  telemetry. Its only outbound calls go to the cloud API and the stack's own
  machines.

It is built for [bige-ops](https://bige.dev), which generates the manifest and
the configuration from a simulation, but nothing here depends on bige-ops: a
fork only needs a manifest and a configuration file.

## Container image

Each release publishes the same minimal image for the guardian and the activity
tap to the public GitHub Container Registry:

```bash
docker pull ghcr.io/simondelamarre/standby-bige-ops:latest
docker pull ghcr.io/simondelamarre/standby-bige-ops:v0.3.4
```

`latest` is a convenient pointer to the latest stable release. Deployments
should pin the immutable digest reported by GHCR; bige-ops does this by default.
It can also rebuild the Dockerfile from the corresponding Git commit directly
on the target VM as an explicit recovery path.

## Status

Early development. The Docker driver runs the whole cycle locally and the
Outscale and OVHcloud drivers are written; their first run on a real account is
next. Do not use it in production yet. Example configuration:
[`examples/outscale`](examples/outscale).

| Driver | Status |
|---|---|
| `docker` (local tests) | Working |
| `outscale` | Implemented (ReadVms, StartVms, StopVms), signing checked against bige-ops; first run on a real account pending |
| `ovh` (Public Cloud) | Implemented (list, shelve, unshelve, start), tested against a fake API; first run on a real account pending |
| `scaleway` | Later |

On OVHcloud the guardian shelves instances instead of stopping them, because a
stopped instance keeps being billed and a shelved one does not:

```json
"driver": {
  "name": "ovh",
  "endpoint": "ovh-eu",
  "service_name": "0123456789abcdef0123456789abcdef",
  "credentials_file": "/etc/standby/ovh.json"
}
```

`endpoint` is `ovh-eu` (default), `ovh-ca` or `ovh-us`, and `service_name` is the
Public Cloud project id. The manifest uses `"provider": "ovh"`.

## Try it locally

You need Docker. Nothing else is installed on your machine: builds and tests run
in the official Go image.

```bash
make test
make local-up
open http://localhost:8088
```

The demo runs a load balancer (Caddy, standing in for the cloud load balancer),
a static sample app with its activity probe, a Redis "database" and the guardian.
It uses the start button and shows its settings (`page.show_setup`):

1. The app page says the stack is up and counts down to the pause.
2. Leave it alone: after `idle_after` (1 minute here) plus the load balancer
   keepalive, the stack sleeps.
3. Reload: the guardian shows its settings and a **Démarrer** button. Click it,
   the page follows the wake-up and reloads on the app.

Only the load balancer publishes a port (`127.0.0.1:8088`), as in the cloud.

```bash
make local-logs      # watch the guardian decide
make local-down
```

## Awake hours

One simple rule: inside the awake ranges the stack stays up, even without
traffic. Outside them it sleeps after `idle_after` without traffic, and wakes on
the next visit (or on a click, if you prefer the button).

```json
{
  "schedule": {
    "timezone": "Europe/Paris",
    "days": ["mon", "tue", "wed", "thu", "fri"],
    "awake": ["08:00-12:00", "14:00-18:00"]
  },
  "idle_after": "60m",
  "wake": { "on_visit": true, "button": false, "schedule": true }
}
```

- `wake.on_visit: true` — a visit wakes the stack automatically, once the
  browser runs the waiting page. Requests that do not run it (robots, webhooks,
  background calls of a tab left open) get a 503 with `Retry-After` and wake
  nothing. Visitors without JavaScript need the button.
- `wake.on_visit: false, wake.button: true` — visitors click "Start".
- `page.show_setup: true` — the waiting page and the status show these
  settings and the time left before the pause.
- `wake.schedule: true` — the stack wakes when a range opens (8:00, 14:00).
  If that wake does not bring it up, it is tried again every 10 minutes (so a
  failing wake does not use up the daily cap). Once the stack has been up in
  a range, stopping it there is a pause on purpose: the schedule leaves it
  stopped until the next range opens or a visit wakes it, guardian restarts
  included. Adjacent ranges (8:00-14:00, 14:00-18:00) are one opening.
- No `schedule` at all — on demand only, for a staging for instance.

Caps count days and months in the schedule's time zone (UTC without one).

The idle clock starts once the last connection to the app closes, or when the
stack came up, whichever is later: a stack started by hand is not put back to
sleep at once. Load
balancers keep their backend connections open for a while after the last
request (about 60 s on an Outscale LBU, 30 s in the local demo),
so the stack falls asleep `idle_after` plus that delay after the last request.

Applications using long-lived WebSockets can opt into
`standby tap --ignore-connections-after 2m`. One continuously-open connection
then stops refreshing the idle clock after two minutes, while every reconnect
is counted as new activity. The default remains conservative and never ignores
an open connection. Pick a delay longer than the load balancer's normal backend
keep-alive, and keep `idle_after` long enough for a genuinely active user. The
machine-readable contract is [`schemas/tap.schema.json`](schemas/tap.schema.json)
so an orchestrator can expose the same option without inventing its own name or
limits.

For request-aware activity, the tap can run as a local reverse proxy. The load
balancer targets the proxy port; every request is still forwarded to the app,
but explicit technical routes can be excluded from the idle clock:

```bash
standby tap \
  --app-port 3001 \
  --proxy-listen :3002 \
  --ignore-request 'GET:/api/admin/workspace/*/queue-status' \
  --ignore-request 'GET:/wp-admin*'
```

This runs on the app VM and does not require Cloudflare, another CDN or an
external WAF. Rules are an allowlist of traffic that is ignored for activity,
not a firewall: matching requests reach the application unchanged and are
logged with the rule that matched. `*` matches within one path segment; `**` is
refused so a typo cannot silently ignore the whole application. A WebSocket
handshake counts once, while the open socket does not keep moving the idle
clock. The portable form contract is published in
[`schemas/tap.schema.json`](schemas/tap.schema.json).

A public URL is scanned by robots all day long (`/.env`, `/wp-config.php`…),
which would keep the idle clock fresh forever. If the app sets a session cookie
for logged-in users, require it:

```bash
standby tap --app-port 3001 --proxy-listen :3002 --activity-cookie session
```

Only requests carrying a non-empty `session` cookie then count as activity; the
others are still forwarded unchanged and counted in `anonymous_requests` on
`/activity`. The flag is repeatable (any of the cookies counts), needs
`--proxy-listen`, and runs after the ignore rules. The cookie value is never
checked: this is an activity heuristic, not access control. To keep logs
readable during a scan, the tap logs the first such request and then at most one
line per minute with the number left out.

Each line the tap logs for a request (counted, ignored or anonymous) also says
who sent it, so an operator can tell a person from a robot without logging
personal data in full: `host` (the name asked for), `user_agent`, `client` (the
address the load balancer saw, cut to its /24 in IPv4 or /48 in IPv6),
`referer` (its origin only, never a path or query) and `cookie` (`session`,
`present` or `none`; cookie values are never read). The client is the last
`X-Forwarded-For` entry, the one the load balancer appends; earlier entries
come from the client and can be forged. Fields are cut to 200 characters and
control characters are dropped.

The guardian does the same for wake requests. Each visit or button press that
asks for a wake logs `wake requested` with its `reason`, whether it `started` a
wake (an awake stack or a reached cap starts nothing), why it was `refused` (an
expired page) and the same visitor fields. Every wake started, scheduled ones
included, is also kept in the state file (`state` in the config, under
`/var/lib/standby` in the container) with its time, reason and sender. The last
50 are kept, so the history survives a new guardian container, unlike its log:
a stack woken without reason can be traced to an open tab, a robot or a person.

## Make the waiting page yours

No fork, no HTML: a few variables in `page` make the page look like your app.

```json
"page": {
  "app_name": "Acme Board",
  "logo": "logo.svg",
  "primary_color": "#3d9e8f",
  "background_color": "#0b0d10",
  "text_color": "#f3f5f8",
  "lang": "fr",
  "contact": "mailto:support@example.com",
  "reason": "",
  "show_reason": true,
  "show_setup": true
}
```

- `app_name` personalises the title and the message ("On rallume Acme Board").
- `logo` (PNG or SVG, 64 KiB at most) is shown on the page and used as its icon.
- `reason` explains why the app sleeps; leave it empty for the built-in text
  about energy and resources, or set `show_reason` to false to hide it.
- `title` and `message` replace the default texts entirely.

See it before deploying, with a simulated wake-up and no machine:

```bash
standby preview --config examples/preview/config.json
```

### Your own HTML

For a page designed to the pixel, `page.template` names an HTML file next to the
configuration. It replaces the built-in page, with its own `<style>` and
`<script>`, and keeps every value above: `{{.Title}}`, `{{.Message}}`,
`{{.Colors.Primary}}`, `{{.LogoURL}}`… It must print `{{.Runtime}}` in its
`<head>`: that line asks for the wake and follows the progress. Mark an element
`data-standby="progress"` and its width follows the wake-up; listen to
`standby:update` for every status. The full list of variables, hooks and events
is in [`docs/page-template.md`](docs/page-template.md), and
[`examples/template`](examples/template) is a working page.

```bash
standby preview --config examples/template/config.json
```

The preview reads the template again at every reload: edit, reload, repeat.

The page is served on your app's own domain, so the guardian keeps it closed:
every value the template prints is escaped, nothing is taken from the visitor,
and the page may load nothing from another origin (no CDN, no font service, no
tracker). Inline images and fonts (`data:`) are allowed. A template that does not
parse or does not print `{{.Runtime}}` is refused by `standby validate`, before
it can replace a running page.

## Why

- **Money.** A sleeping machine no longer bills compute. Disks, public IPs and
  the load balancer still do, and bige-ops shows them before you enable
  standby. Reserved machines are paid whatever happens: standby only helps on
  demand.
- **Resources.** A machine that sleeps leaves the processor and memory of its
  host free. Less work means less electricity, less heat, so less energy and
  water spent on cooling. We do not publish a figure per machine: it depends on
  the data centre. We measure what can be measured: the hours your stack sleeps.

Documentation in French: [`docs/index.html`](docs/index.html), published with
GitHub Pages.

## How it works

| Piece | Where it runs | Role |
|---|---|---|
| `standby run` | guardian VM | Reads the state from the cloud API, applies the schedule and the idle rule, starts and stops machines, serves the waiting page and its health endpoint |
| `standby tap` | app VM | Counts incoming connections, or locally proxies HTTP for request-aware rules, and answers the load balancer health check on a separate port so health checks never count as traffic |

When several machines serve the app behind the load balancer, each runs its
own tap and `tap.urls` lists them all. Traffic on any of them keeps the stack
awake, and a tap the guardian cannot read keeps it awake too.

The guardian reads two files:

- **`manifest.json`**, generated by bige-ops: the machines it may drive, in wake
  order, with their probes. Any machine outside the manifest is refused.
  Schema: [`schemas/manifest.schema.json`](schemas/manifest.schema.json).
- **`config.json`**: schedule, idle delay, caps, waiting page.
  Schema: [`schemas/config.schema.json`](schemas/config.schema.json).

The waiting page answers `503` with `Retry-After`, polls
`/_standby/status` (schema: [`schemas/status.schema.json`](schemas/status.schema.json))
every 3 seconds and reloads once the app is ready. Without JavaScript it
reloads every 60 seconds. `/robots.txt`, `/favicon.ico` and `/.well-known/*`
never wake the stack.

### During a deploy

A deploy holds the guardian instead of stopping it: it writes the Unix time
the hold ends to `hold-until`, next to the state file, and removes it when
done. While held, the guardian neither sleeps nor wakes the stack, and it
reports healthy only while the app fails the tap's `/health`: the load
balancer sends visitors to an "update in progress" page (phase `updating`)
for the seconds the container is replaced, never to an error. The end time
bounds a deploy that died without removing the file.

## Security

Read [`THREAT_MODEL.md`](THREAT_MODEL.md) and [`PERMISSIONS.md`](PERMISSIONS.md)
before deploying. Report vulnerabilities as described in
[`SECURITY.md`](SECURITY.md).

## License

[Apache-2.0](LICENSE).
