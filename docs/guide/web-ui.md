# Web UI and metrics

The controller can serve a read-only dashboard for servers, scale sets,
runners, jobs and events. It also serves a JSON API and Prometheus metrics.
Use [`fc-scaleset ctl`](controller.md#seeing-what-its-doing) for operations.

![Dark-mode overview with fleet health, capacity, runner activity and the latest events](./web-overview.png)

Use a row or health warning to drill into a server, scale set or runner.
The screenshots show a synthetic fleet.

![Light-mode server detail with resource charts and readiness checks](./web-server.png)

## Turning it on

Build with the UI to get the dashboard. A Go-only build still serves the API
and metrics, but displays a placeholder instead of the dashboard.

```sh
(cd web && npm ci && npm run build)
CGO_ENABLED=0 go build -trimpath -tags ui -o bin/fc-scaleset .
```

Run `fc-scaleset controller hash-password` at a terminal. Copy its bcrypt
hash to a private file (mode `0600`, owned by the controller's user).
Set the path in `controller.yaml`:

```yaml
web:
  listen: '127.0.0.1:8080'
  passwordFile: /etc/fc-scaleset/ui-password
  # metricsTokenFile: /etc/fc-scaleset/metrics-token
```

Restart the controller to enable the listener. It defaults to loopback and
has its own port, separate from the agent API. For access from your machine,
use SSH forwarding and browse to `http://127.0.0.1:8080`:

```sh
ssh -N -L 127.0.0.1:8080:127.0.0.1:8080 controller.example.com
```

A non-loopback listener requires `certFile` and `keyFile`. Alternatively,
terminate HTTPS at a reverse proxy and use a loopback listener. Set
`trustedProxies` to the addresses of the proxies you control. The proxy must
overwrite `X-Forwarded-Proto` with `https` and append its upstream peer to
`X-Forwarded-For` (or replace it at the edge). Don't configure a broad subnet
or a proxy that forwards a client-supplied scheme unchanged.

`systemctl reload fc-scaleset-controller` rereads the password, metrics
token, trusted proxies and TLS pair. Rotating the password signs everyone
out. An invalid configuration keeps the previous settings. Changing the
listen address or adding or removing `web` requires a restart.

## Scraping metrics

Set `metricsTokenFile` to a private file containing a random bearer token.
Use the same token on the Prometheus side. This token doesn't grant access
to the API or dashboard.

```yaml
scrape_configs:
  - job_name: fc-scaleset
    scheme: https
    static_configs:
      - targets: ['controller.example.com:8080']
    authorization:
      credentials_file: /etc/prometheus/fcs-metrics-token
```

See [the web design](../design/06-web-ui.md#prometheus) for metric names
and [the API table](../design/06-web-ui.md#json-api) for endpoints.
`/healthz` and `/readyz` are unauthenticated on both the agent and web
listeners. Only the web listener serves `/metrics`.
