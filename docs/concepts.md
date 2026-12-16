# Concepts

## Scenario structure

A scenario is a YAML file that defines a benchmark along four orthogonal axes:

| Axis | What it describes | Examples |
|---|---|---|
| **Target** | Database under test | `docker-compose`, `opentofu`, `supabase` |
| **Workload** | Load to generate | `go-tpc`, `k6`, `shell` |
| **Driver** | Where the load generator runs | `local`, `ec2` |
| **Collector** | Where results go | `stdout`, `victoriametrics` |

benchctl calls providers and adapters as executables; it delegates to docker-compose, opentofu, and Kubernetes rather than reimplementing them. The YAML describes *what* you want; providers handle *how*.

## Run lifecycle

Every scenario execution is a **run**, tracked by a run ID through a fixed sequence of phases:

```
provision → driver.setup → workload.execute → driver.collect → teardown
```

Teardown always runs in reverse order, driver first and then target, even when an earlier phase fails.

Before it provisions anything, `benchctl run` can run a command from the scenario on the operator machine. See [Before-provision command](#before-provision-command).

## Domain model

![Domain model](benchmark_framework_domain_model.svg)

## Scenario YAML reference

```yaml
apiVersion: bench/v1
kind: Scenario
metadata:
  name: postgres-tpcc-local
  labels:
    engine: postgres
    workload: tpcc

# Inputs let callers parameterize the scenario at runtime with --set.
inputs:
  warehouses: { type: int,      default: 1    }
  threads:    { type: int,      default: 2    }
  duration:   { type: duration, default: 1m   }
  collector:  { type: string,   default: stdout }

target:
  provider: docker-compose
  config:
    services:
      - name: postgres
        definition: ./services/postgres/docker-compose.yml
        vars:
          image: "postgres:17"
          user: bench
          password: bench
          db: tpcc

# A suite lists benchmarks; each benchmark lists the steps to run in order.
suite:
  benchmarks:
    - name: postgres
      using: postgres          # a service name from target.config.services
      steps:
        - name: get-pg-version
          type: metadata
          command: sql
          args:
            name: pg_version
            query: "SELECT version()"
        - name: prepare-warehouses
          type: go-tpc
          command: prepare
          args:
            warehouses: "{{ inputs.warehouses }}"
        - name: benchmark
          type: go-tpc
          command: run
          args:
            warehouses: "{{ inputs.warehouses }}"
            threads:    "{{ inputs.threads }}"
            time:       "{{ inputs.duration }}"

driver:
  provider: local

# collector.provider can reference an input to make it switchable at runtime.
collector:
  provider: "{{ inputs.collector }}"
```

## Before-provision command

A scenario can declare `before-provision`, a shell command that `benchctl run` runs on your machine before it provisions anything. Use it to generate input files that the run needs, for example a list of user IDs whose length depends on an input.

```yaml
before-provision: >-
  mkdir -p data &&
  seq 1 {{ inputs.users }} > data/user-ids.txt
```

- The value is a shell script and can have more than one line. benchctl runs it with `sh -e -c`, so a command that fails stops the script. Some commands are exceptions, for example a command in a pipeline that is not the last command, or a command in an `&&` or `||` list that is not the last item.
- The value can contain `{{ inputs.<name> }}` expressions. Other expressions, such as `{{ target.outputs.<key> }}`, are an error, because no target exists yet. benchctl reads every `{{ … }}` in the script as a template, so the script cannot contain other `{{ … }}` text, such as `docker inspect -f '{{.Id}}'`.
- benchctl inserts input values into the script as text before the shell reads it. Double quotes, as in `touch "{{ inputs.name }}"`, keep a value with spaces as one word. They do not stop shell syntax in the value: `$(...)` still runs, and a `"` ends the quotes. Use only input values that you trust.
- The command runs in the directory of the scenario file and gets the environment of benchctl.
- Shell steps do not run in the scenario directory. They run in the directory where benchctl started, and on a remote driver in the home directory of the driver. A relative path in a shell step can therefore point to a different file than the same path in the command.
- benchctl prints the resolved command and shows stdout and stderr of the command while it runs. If the command redirects stdout to a file, for example with `> file`, only stderr shows on screen.
- If the command exits with a non-zero status, the run fails before benchctl provisions anything. The error contains the exit status, and the run record shows the error.
- The command runs before benchctl uploads the subdirectories of the scenario directory to a remote driver (`--async` runs on `ec2` or `gce`). A file that the command writes in such a subdirectory therefore reaches the driver. A file in the scenario directory itself does not, because benchctl uploads only the scenario file and the subdirectories of its directory.
- `benchctl validate`, `benchctl info`, `benchctl resume` and `benchctl teardown` do not run the command. `benchctl resume` runs on the driver after the handoff, and the files in subdirectories are already there.
- The command runs every time you start a run. Make it idempotent.

## Template variables

Values in a scenario YAML can reference:

| Expression | Resolves to |
|---|---|
| `{{ inputs.<name> }}` | Resolved input value (default or `--set` override) |
| `{{ target.outputs.<key> }}` | Output from the target provider (e.g. host, port) |

## Inputs

Override any input at runtime with `--set`:

```bash
./benchctl run scenario.yaml --set warehouses=50 --set duration=30m
```

Supported types: `int`, `string`, `duration`, `bool`, `list`.

Run `benchctl info scenario.yaml` to list a scenario's declared inputs (with their type, current
value, and whether they're required) along with its fixtures and benchmark steps, without running
it. Add `--set` to preview the effect of an override, for example on a fixture's resolved values,
before committing to a run.

## k6 steps

A `type: k6` step runs `k6 run` with the script in `command`. Each step argument becomes a k6 option, in sorted order: `vus: "10"` becomes `--vus 10`, and an empty value becomes a bare flag. An argument with the prefix `env.` is the exception; see below.

benchctl passes the target outputs to the k6 process as environment variables with the same names, so a script reads them from `__ENV`, for example `__ENV.host` or `__ENV.password`. A step with `using: db` gets the `docker-compose` outputs without the `service.db.` prefix, so the script reads `__ENV.host`. A step without `using` gets the full names, and a name with a dot needs the bracket form, for example `__ENV["service.db.host"]`. The outputs do not appear on the k6 command line, so the run log does not show them. benchctl always runs k6 with `--include-system-env-vars`, so `K6_INCLUDE_SYSTEM_ENV_VARS=false` has no effect and the script gets the full environment of benchctl.

An output takes precedence over an environment variable of the same name that benchctl itself got. The outputs reach the k6 process itself, so an output named, for example, `PATH`, `HTTP_PROXY` or `K6_VUS` would also change how k6 runs. Do not give a target output a name that k6 or its child processes read, such as `K6_*`, `PATH` or `HTTP_PROXY`.

An `env.` argument, such as `env.profile`, becomes an environment variable of the k6 process instead of a k6 option. The script reads the value of `env.NAME` from `__ENV.NAME`. Use `env.` arguments to pass scenario inputs to the script, also on a remote load driver, which does not get the environment of your shell:

```yaml
- name: load
  type: k6
  command: k6/density.js
  args:
    env.profile: "{{ inputs.profile }}"
    env.settle_minutes: "{{ inputs.settle_minutes }}"
```

Like the target outputs, the values of `env.` arguments do not appear on the k6 command line. An `env.` argument takes precedence over a target output of the same name. Do not give an `env.` argument a name that k6 or its child processes read, such as `K6_*`, `PATH` or `HTTP_PROXY`. The adapter always sets `K6_DEPENDENCIES_MANIFEST`, so an `env.` argument cannot change it. Scenario validation rejects an `env.` argument with an empty name or a name that contains `=`.

## Shell steps

A `type: shell` step runs `args.command` with `sh -c` on the machine that runs the suite: your machine, or the driver for an `--async` run. The command gets the environment of benchctl. Its stdout and stderr go to the run output, and a non-zero exit status fails the step.

benchctl also passes the target outputs to the command as environment variables. The name of each variable is `TARGET_OUTPUT_` followed by the output name. Each character of the output name that a shell does not accept in a variable name is replaced with `_`. For example, the output `host` is `$TARGET_OUTPUT_host`, and `service.db.host` is `$TARGET_OUTPUT_service_db_host`.

Use the variables for outputs whose name contains a value that is only known at run time. A `{{ target.outputs.<key> }}` template cannot name such an output. For example, the `supabase` provider gives `project_refs`, a comma-separated list, and one `api_url_<ref>` for each project:

```yaml
- name: load-all-projects
  type: shell
  args:
    command: |
      for ref in $(echo "$TARGET_OUTPUT_project_refs" | tr , ' '); do
        eval "url=\$TARGET_OUTPUT_api_url_$ref"
        echo "project $ref: $url"
      done
```

Given `eval` runs the given text as code, make sure you only use it with values that you trust.

- If the benchmark has `using: <service>`, every shell step of that benchmark gets only the outputs of that service, and the `service.<service>.` prefix is removed from their names. For example, with `using: db` the output `service.db.host` is `$TARGET_OUTPUT_host`.
- Variables are safer than templates for secrets, as templated values are put into the command line text.
- Empty or duplicate variable names will fail the step.
- An output takes precedence over a variable with the same name in the environment of the benchctl process.

### Result files

On a remote driver, `benchctl fetch` copies the files that match `results_*.json` from the home directory of the driver. Either the shell command itself or the tool that it calls can make sure the results are collected by writing files with names that match this pattern.

## Run metadata

A `type: metadata` step records one value under `args.name`. benchctl shows these values under `Metadata` in `benchctl status <run-id>` and pushes them to the state store after `driver.collect` completes. The step's `command` selects what to record:

- `sql` (the default) runs `args.query` and records the single value it returns.
- `rtt` times network round trips from the driver instance to the target, in microseconds. Use it as a colocation check.

```yaml
- name: network-rtt-baseline
  type: metadata
  command: rtt
  args:
    name: network_rtt
```

## k6 adapter

A `type: k6` step runs a k6 script. The `command` field is the script path, relative to the scenario file. benchctl passes the connection values of the target service to the script as `__ENV.host`, `__ENV.port`, `__ENV.user`, `__ENV.password`, `__ENV.db` and `__ENV.sslmode`. See `scenarios/postgres-k6-sql-local.yaml` and `scenarios/k6/sql-smoke.js` for an example that sends raw SQL.

The adapter runs the `k6` from `PATH`, which must be k6 v2. `mise run install-k6` installs the pinned release. The adapter pins k6, the xk6-sql extension and its Postgres driver (`k6/x/sql` and `k6/x/sql/driver/postgres`) in the `pins` list in `internal/adapters/k6/adapter.go`, and passes the pins to k6 in the `K6_DEPENDENCIES_MANIFEST` environment variable. If `K6_DEPENDENCIES_MANIFEST` is already set in the environment, the value of the adapter replaces it. benchctl reports the pins as the labels `k6_version`, `k6_xk6_sql_version` and `k6_xk6_sql_driver_postgres_version`. These labels show the pins, not the versions that ran: every result of a scenario that contains a k6 step has them, also the results of other workloads and of scripts that do not import xk6-sql. The k6 summary does not show the k6 version.

k6 uses automatic extension resolution. k6 gets a complete k6 binary with the pinned versions from Grafana's build service (`ingest.k6.io`) in two cases: the script imports an extension that the k6 in `PATH` does not contain, or the k6 in `PATH` has a different version than the k6 pin. In the second case, every k6 step gets a binary, also a step whose script imports no extension. k6 asks the build service on every such step, also when the binary is in its cache, so the machine that runs the step needs access to the internet and the service must be available. The cache saves only the download of the binary (about 60 MB). The cache is `k6/builds` in the user cache directory (`~/.cache` on Linux, `~/Library/Caches` on macOS). benchctl does not delete old binaries.

A script with a `"use k6 with ..."` directive sets its own version for that dependency. The pin does not apply to that dependency, and its label does not show the version that ran.

To update a pin, change the `pins` list. Keep the k6 version equal to `K6_VERSION` in the `install-k6` task in `mise.toml` and in `deployments/ec2/loaddriver-k6/main.tf`. A test in the k6 package fails if they differ. Grafana's extension catalog for k6 v2 (`https://registry.k6.io/v2/catalog.json`) lists the versions that the build service can build.

## Collector

Pass `--set collector=victoriametrics` at runtime to push metrics to VictoriaMetrics instead of printing them:

```bash
./benchctl run scenarios/postgres-tpcc-local.yaml --set collector=victoriametrics
```

See [metrics.md](metrics.md) for configuration details.

## Fixtures

Fixtures run a benchmark over the Cartesian product of parameter values, so a single scenario file can sweep client counts, dataset sizes, or protocol variants. See [fixtures.md](fixtures.md).
