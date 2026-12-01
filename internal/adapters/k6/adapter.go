// Package k6 implements a WorkloadAdapter for the k6 load testing tool.
// See https://grafana.com/docs/k6/latest/
package k6

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/dbarena/benchctl/internal/engine"
	"github.com/dbarena/benchctl/internal/schema"
)

// cmdRunner runs name with args. env holds KEY=VALUE pairs that the child
// process gets in addition to the parent's environment; a pair in env takes
// precedence over an inherited variable of the same name.
type cmdRunner func(ctx context.Context, out io.Writer, env []string, name string, args ...string) ([]byte, error)

// pins are the versions of k6 and its extensions for every k6 step. k6 v2
// reads them from K6_DEPENDENCIES_MANIFEST. k6 gets a k6 binary with the pinned
// versions from Grafana's build service (automatic extension resolution) if the
// script imports a pinned extension, or if the k6 in PATH has a different
// version than the k6 pin. Then it runs that binary.
//
// k6 has no label: the k6_version info label comes from summary.json, which
// shows the k6 version that ran.
var pins = []struct{ dependency, version, label string }{
	{"k6", "v2.4.0", ""},
	{"k6/x/sql", "v1.2.4", "k6_xk6_sql_version"},
	{"k6/x/sql/driver/postgres", "v0.3.3", "k6_xk6_sql_driver_postgres_version"},
}

// Adapter implements engine.WorkloadAdapter for k6.
type Adapter struct {
	run cmdRunner
	out io.Writer
}

// New returns an Adapter that streams k6 output to stdout.
func New() *Adapter {
	return &Adapter{run: execRun, out: os.Stdout}
}

// newWithRunner returns an Adapter with an injected runner, for testing.
func newWithRunner(r cmdRunner) *Adapter {
	return &Adapter{
		run: r,
		out: io.Discard,
	}
}

// Run executes the k6 benchmark and returns parsed metrics.
func (a *Adapter) Run(ctx context.Context, outputs engine.Outputs, step schema.SuiteStep) (engine.Metrics, error) {
	// The manifest comes last, so that it takes precedence over a target
	// output of the same name.
	env := append(buildEnv(outputs), "K6_DEPENDENCIES_MANIFEST="+dependenciesManifest())
	out, err := a.run(ctx, a.out, env, "k6", buildCmd(step)...)
	if err != nil {
		return nil, fmt.Errorf("k6 run: %w\noutput: %s", err, out)
	}

	metrics, err := parseMetrics()
	if err != nil {
		return nil, fmt.Errorf("k6 parse metrics: %w", err)
	}

	return metrics, nil
}

// VersionInfo returns the pinned versions of the k6 extensions. k6 runs with
// these versions unless a script sets its own "use k6" directive.
func (a *Adapter) VersionInfo(context.Context) map[string]string {
	info := make(map[string]string, len(pins))
	for _, p := range pins {
		if p.label != "" {
			info[p.label] = p.version
		}
	}
	return info
}

// dependenciesManifest returns the JSON value of K6_DEPENDENCIES_MANIFEST,
// which pins each dependency to one exact version.
func dependenciesManifest() string {
	m := make(map[string]string, len(pins))
	for _, p := range pins {
		m[p.dependency] = "=" + strings.TrimPrefix(p.version, "v")
	}
	b, _ := json.Marshal(m) // a map of strings always marshals
	return string(b)
}

// buildCmd constructs the arguments of the k6 invocation.
//
// step.Command is the script file path. step.Args become k6 options in sorted
// order:
//
// * a non-empty value gives "--key value"
// * an empty value becomes a bare "--key"
//
// Target outputs go to the environment; see buildEnv.
func buildCmd(step schema.SuiteStep) []string {
	// --include-system-env-vars is the default of "k6 run"; setting it makes
	// the contract with buildEnv explicit. The flag also overrides
	// K6_INCLUDE_SYSTEM_ENV_VARS=false, because without it the script would
	// not get the outputs.
	args := []string{"run", "--summary-export", "summary.json", "--new-machine-readable-summary", "--include-system-env-vars"}

	for _, k := range slices.Sorted(maps.Keys(step.Args)) {
		if v := step.Args[k]; v == "" {
			args = append(args, "--"+k)
		} else {
			args = append(args, "--"+k, v)
		}
	}

	if step.Command != "" {
		args = append(args, step.Command)
	}

	return args
}

// buildEnv returns the target outputs as KEY=VALUE pairs, sorted by key. A
// k6 script reads them from __ENV under the output's own name, for example
// __ENV.host or __ENV["service.db.host"]. The outputs stay off the command
// line, so secrets such as the password do not show in the process list or
// the run log.
//
// The pairs reach the k6 process itself, not only the script's __ENV. An
// output named PATH, HTTP_PROXY or K6_* would therefore change how k6 runs.
// Today all provider outputs are lowercase (host, api_url_<ref>), dotted
// (service.<name>.host) or start with "_" (_tofu_work_dir), so none of them
// collides with such a variable.
func buildEnv(outputs engine.Outputs) []string {
	env := make([]string, 0, len(outputs))
	for _, k := range slices.Sorted(maps.Keys(outputs)) {
		env = append(env, k+"="+outputs[k])
	}
	return env
}

// parseMetrics reads summary.json from the current working directory and
// extracts the metrics k6 wrote there.
func parseMetrics() (engine.Metrics, error) {
	data, err := os.ReadFile("summary.json")
	if err != nil {
		return nil, fmt.Errorf("read summary.json: %w", err)
	}

	m := engine.Metrics{
		"raw_output": string(data),
	}

	var summary map[string]any
	if err := json.Unmarshal(data, &summary); err != nil {
		return nil, fmt.Errorf("unmarshal k6 summary.json: %w", err)
	}

	structured := extractMetrics(summary)
	m[engine.StructuredKey] = structured

	return m, nil
}

// extractMetrics processes the k6 --new-machine-readable-summary JSON format.
// Top-level keys: metadata, config, results.metrics (array of metric objects).
func extractMetrics(summary map[string]any) engine.StructuredMetrics {
	var sm engine.StructuredMetrics
	sm.InfoLabels = make(map[string]string)

	if metadata, ok := summary["metadata"].(map[string]any); ok {
		if v, ok := metadata["k6_version"].(string); ok {
			sm.InfoLabels["k6_version"] = v
		}
		if v, ok := metadata["generated_at"].(string); ok {
			sm.InfoLabels["generated_at"] = v
		}
	}

	if config, ok := summary["config"].(map[string]any); ok {
		if v, ok := config["duration"].(float64); ok {
			sm.InfoLabels["duration"] = fmt.Sprintf("%v", v)
		}
		if v, ok := config["execution"].(string); ok {
			sm.InfoLabels["execution"] = v
		}
	}

	results, ok := summary["results"].(map[string]any)
	if !ok {
		return sm
	}
	metricsRaw, ok := results["metrics"].([]any)
	if !ok {
		return sm
	}

	for _, raw := range metricsRaw {
		metric, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := metric["name"].(string)
		typ, _ := metric["type"].(string)
		values, ok := metric["values"].(map[string]any)
		if name == "" || typ == "" || !ok {
			continue
		}
		labels := map[string]string{"type": typ}
		cleanName := name
		if strings.HasPrefix(name, "http_req_duration") {
			labels["expected_response"] = "null"
			if i := strings.IndexByte(name, '{'); i != -1 {
				cleanName = name[:i]
				inner := name[i+1 : len(name)-1] // e.g. "expected_response:true"
				if after, ok := strings.CutPrefix(inner, "expected_response:"); ok {
					if after == "true" || after == "false" {
						labels["expected_response"] = after
					}
				}
			}
		}
		processMetricValues(cleanName, typ, values, labels, &sm)
	}

	return sm
}

// processMetricValues emits MetricPoints for a single k6 metric.
func processMetricValues(name, typ string, values map[string]any, baseLabels map[string]string, sm *engine.StructuredMetrics) {
	family := mapK6MetricName(name)

	switch typ {
	case "counter":
		if v, ok := values["count"].(float64); ok {
			sm.Points = append(sm.Points, engine.MetricPoint{Family: family, Labels: baseLabels, Value: v})
		}
	case "gauge":
		if v, ok := values["value"].(float64); ok {
			sm.Points = append(sm.Points, engine.MetricPoint{Family: family, Labels: baseLabels, Value: v})
		}
	case "trend", "rate":
		stats := make([]string, 0, len(values))
		for k := range values {
			stats = append(stats, k)
		}
		slices.Sort(stats)
		for _, stat := range stats {
			v := values[stat]
			if v == nil {
				continue
			}
			val, ok := v.(float64)
			if !ok {
				continue
			}
			l := make(map[string]string, len(baseLabels)+1)
			for k, v := range baseLabels {
				l[k] = v
			}
			l["stat"] = stat
			sm.Points = append(sm.Points, engine.MetricPoint{Family: family, Labels: l, Value: val})
		}
	}
}

// mapK6MetricName converts k6 metric names to Prometheus-style metric family names.
func mapK6MetricName(k6Name string) string {
	return "k6_" + k6Name
}

// stopWait is how long execRun waits for k6 to stop after ctx ends, before it
// kills all processes in the k6 process group. It is a variable for tests.
var stopWait = 30 * time.Second

func execRun(ctx context.Context, out io.Writer, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// exec uses the last value of a duplicate key, so env takes precedence
	// over an inherited variable of the same name.
	cmd.Env = append(os.Environ(), env...)
	// For a script with extensions, k6 starts a second k6 as its child process
	// and does not send signals on to it. So k6 runs in its own process group,
	// and when ctx ends, all processes in the group get SIGTERM.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.WaitDelay = stopWait
	var buf bytes.Buffer
	w := io.Writer(&buf)
	if out != nil && out != io.Discard {
		fmt.Fprintf(out, "$ %s %s\n", name, strings.Join(args, " "))
		w = io.MultiWriter(out, &buf)
	}
	cmd.Stdout = w
	cmd.Stderr = w
	err := cmd.Run()
	if ctx.Err() != nil && cmd.Process != nil {
		// After stopWait, os/exec kills only the k6 that it started. A child
		// k6 that did not stop after SIGTERM can still run, so kill the group.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return buf.Bytes(), err
}
