# Metrics

benchctl pushes benchmark metrics (TPM, latency percentiles, run info) to VictoriaMetrics, and Grafana displays them.

## Configuration

### VictoriaMetrics

If your benchctl was distributed with a shared configuration, it may already set the config keys below (`benchctl config show` can tell you where values are set). Otherwise set them in the user configuration (`~/.benchctl/config.yaml`) with `benchctl config set`, e.g. `benchctl config set metrics.endpoint <url>`. A key set in the user configuration will override the key in the shared configuration. The two secrets have no config key and come only from the environment.

| Config key | Env var | Purpose |
|---|---|---|
| `metrics.endpoint` | `BENCHCTL_METRICS_ENDPOINT` | VictoriaMetrics base URL (e.g. `http://localhost:8428`) |
| - | `BENCHCTL_METRICS_TOKEN` | Bearer token (secret); takes precedence over username/password |
| `metrics.username` | `BENCHCTL_METRICS_USERNAME` | Basic Auth username |
| - | `BENCHCTL_METRICS_PASSWORD` | Basic Auth password (secret) |

Each `BENCHCTL_METRICS_*` environment variable overrides the corresponding config key when set.

The `victoriametrics` collector checks the endpoint URL and credentials against the import endpoint before a run starts, so a missing or invalid token fails immediately instead of after the benchmark.

### Grafana

| Variable | Purpose |
|---|---|
| `BENCHCTL_GRAFANA_URL` | Grafana base URL (e.g. `https://grafana.example.com`) |
| `BENCHCTL_GRAFANA_SERVICE_TOKEN` | Service account token with Editor role |

## Local observability stack

For development, run a local VictoriaMetrics and Grafana stack:

```bash
mise run observability-up     # start VM + Grafana (http://localhost:3000)
mise run observability-down   # stop containers, preserve data
mise run observability-reset  # stop and wipe all data
```

The local stack needs no authentication. Set `BENCHCTL_METRICS_ENDPOINT=http://127.0.0.1:8428`.

Open http://localhost:3000 in a browser to access Grafana (user: `admin`, password: `admin`).

**macOS note:** use the literal `127.0.0.1`, not `localhost`. On macOS `localhost` resolves to `::1`, and the Docker-hosted VictoriaMetrics resets IPv6 connections. Grafana on port 3000 works with either address.

```bash
export BENCHCTL_METRICS_ENDPOINT=http://127.0.0.1:8428
```

## Running with metrics

Pass `--set collector=victoriametrics` to push metrics instead of printing them:

```bash
BENCHCTL_METRICS_ENDPOINT=https://victoria.example.com \
BENCHCTL_METRICS_TOKEN=<token> \
  ./benchctl run --async my-scenario.yaml --set collector=victoriametrics
```

## k6 metrics

The k6 adapter turns every k6 metric into the metric family `k6_<name>`. A trend has one series per stat, with the label `stat`, for example `stat="p99"`.

**Trend stats.** Set the stats with the step argument `summary-trend-stats`, for example `summary-trend-stats: "med,p(90),p(99),count"`. The adapter writes a percentile `p(99)` as `stat="p99"`. The adapter uses the legacy summary format on purpose: the summary format of `--new-machine-readable-summary` has a fixed set of trend stats (avg, min, med, max, p90, p95) and leaves out `p(99)` and `count` (checked with k6 v2.4.0).

**Submetrics and tags.** k6 writes a submetric to the summary only if the script has a threshold for it. To get a submetric, add a threshold that always passes:

```javascript
export const options = {
  thresholds: {
    'sql_req_duration{phase:measure,tier:light,op:read}': ['max>=0'],
  },
};
```

The adapter turns the tags of the submetric into labels of the same family:

```
k6_sql_req_duration{type="trend",stat="p99",phase="measure",tier="light",op="read",run_id="…"} 23.4
```

- A tag name must be a valid label name (`[a-zA-Z_][a-zA-Z0-9_]*`). The adapter skips a submetric with an invalid tag name and prints a warning.
- A tag name that the adapter, the engine or a target provider also sets as a label (`type`, `stat`, `step`, `run_id`, `scenario`, `benchmark`, `service`, `iteration`, `project_id`, or a name that starts with `fixture_` or `__`) gets the prefix `tag_`, for example `tag_stat`. The tags `name` and `value` also get the prefix, because they are fields of each record in `results_*.json`. For example, k6's default HTTP tag `name` becomes the label `tag_name`. A tag overwrites a label from the scenario's `metadata.labels` that has the same name.
- `http_req_duration` always has the label `expected_response`. Without the tag, its value is `null`.

**Cardinality.** Each submetric gives one series per stat and run. For example, 400 submetrics with 4 stats give 1,600 series per run. Limit the stats with `summary-trend-stats` to the ones that a dashboard uses.

**Raw samples.** A step can write every sample to a file with the step argument `out`, for example `out: "csv=raw_k6_density.csv.gz"`. On a remote driver, `benchctl fetch` copies files named `raw_k6_*.csv.gz` from the home directory of the driver, where k6 runs.
