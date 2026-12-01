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
	"regexp"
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
// label is the name of the info label that shows the pin. Every pin needs one.
var pins = []struct{ dependency, version, label string }{
	{"k6", "v2.4.0", "k6_version"},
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
	vars, err := stepEnv(step)
	if err != nil {
		return nil, fmt.Errorf("k6: %w", err)
	}
	// For a name that occurs twice, the last pair wins: an env. argument takes
	// precedence over a target output, and the manifest over both.
	env := slices.Concat(buildEnv(outputs), vars, []string{"K6_DEPENDENCIES_MANIFEST=" + dependenciesManifest()})
	out, err := a.run(ctx, a.out, env, "k6", buildCmd(step)...)
	if err != nil {
		return nil, fmt.Errorf("k6 run: %w\noutput: %s", err, out)
	}

	metrics, warnings, err := parseMetrics()
	if err != nil {
		return nil, fmt.Errorf("k6 parse metrics: %w", err)
	}
	for _, w := range warnings {
		fmt.Fprintf(a.out, "warning: k6 summary: %s\n", w)
	}

	return metrics, nil
}

// VersionInfo returns the pinned versions of k6 and its extensions. k6 runs
// with these versions unless a script sets its own "use k6" directive. The
// summary.json of k6 does not show the k6 version that ran.
func (a *Adapter) VersionInfo(context.Context) map[string]string {
	info := make(map[string]string, len(pins))
	for _, p := range pins {
		info[p.label] = p.version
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
// The env. arguments and the target outputs go to the environment; see
// stepEnv and buildEnv.
func buildCmd(step schema.SuiteStep) []string {
	// --include-system-env-vars is the default of "k6 run"; setting it makes
	// the contract with buildEnv explicit. The flag also overrides
	// K6_INCLUDE_SYSTEM_ENV_VARS=false, because without it the script would
	// not get the outputs.
	//
	// The legacy --summary-export format (without --new-machine-readable-summary)
	// holds every stat that --summary-trend-stats asks for, such as p(99) and
	// count. The new machine-readable summary of k6 v2 has a fixed set of
	// trend keys (avg, min, med, max, p90, p95) and drops the others.
	args := []string{"run", "--summary-export", "summary.json", "--include-system-env-vars"}

	for _, k := range slices.Sorted(maps.Keys(step.Args)) {
		if strings.HasPrefix(k, schema.K6EnvArgPrefix) {
			continue
		}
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

// stepEnv returns the env. arguments of the step ("env.NAME") as NAME=VALUE
// pairs, sorted by name. A scenario uses them to pass values such as its
// inputs to the script, which reads them from __ENV.NAME. The values stay off
// the command line, as the target outputs do. Scenario validation rejects an
// invalid name before the run; stepEnv checks it again for callers that skip
// validation.
func stepEnv(step schema.SuiteStep) ([]string, error) {
	var env []string
	for _, k := range slices.Sorted(maps.Keys(step.Args)) {
		name, ok, err := schema.K6EnvArgName(k)
		if err != nil {
			return nil, err
		}
		if ok {
			env = append(env, name+"="+step.Args[k])
		}
	}
	return env, nil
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
// extracts the metrics k6 wrote there. It also returns warnings about
// submetrics that it skipped.
func parseMetrics() (engine.Metrics, []string, error) {
	data, err := os.ReadFile("summary.json")
	if err != nil {
		return nil, nil, fmt.Errorf("read summary.json: %w", err)
	}

	m := engine.Metrics{
		"raw_output": string(data),
	}

	var summary map[string]any
	if err := json.Unmarshal(data, &summary); err != nil {
		return nil, nil, fmt.Errorf("unmarshal k6 summary.json: %w", err)
	}

	structured, warnings, err := extractMetrics(summary)
	if err != nil {
		return nil, nil, err
	}
	m[engine.StructuredKey] = structured

	return m, warnings, nil
}

// extractMetrics processes the legacy k6 --summary-export format: the
// top-level key "metrics" maps each metric name to its values. A name can be a
// submetric, such as "sql_req_duration{tier:light,op:read}"; k6 writes one
// entry per submetric that a threshold of the script names. The submetric's
// tags become labels of the metric family, here k6_sql_req_duration with
// tier="light" and op="read".
//
// The format has no type field, so metricType infers it from the value keys.
//
// A summary without the "metrics" object is an error. k6 writes such a
// summary when --new-machine-readable-summary or
// K6_NEW_MACHINE_READABLE_SUMMARY=true is set, and the run would otherwise
// have no metrics.
func extractMetrics(summary map[string]any) (engine.StructuredMetrics, []string, error) {
	sm := engine.StructuredMetrics{InfoLabels: map[string]string{}}
	var warnings []string

	metricsRaw, ok := summary["metrics"].(map[string]any)
	if !ok {
		return sm, nil, fmt.Errorf(`summary.json has no top-level "metrics" object; ` +
			`k6 probably wrote the new machine-readable summary format ` +
			`(--new-machine-readable-summary or K6_NEW_MACHINE_READABLE_SUMMARY=true), ` +
			`which the k6 adapter does not support`)
	}

	for _, name := range slices.Sorted(maps.Keys(metricsRaw)) {
		values, ok := metricsRaw[name].(map[string]any)
		if !ok {
			continue
		}
		base, tags, err := parseMetricName(name)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skipped %q: %v", name, err))
			continue
		}
		typ := metricType(values)
		labels := map[string]string{"type": typ}
		for k, v := range tags {
			labels[k] = v
		}
		if base == "http_req_duration" {
			if _, ok := labels["expected_response"]; !ok {
				// Existing dashboards select on this label, so the
				// untagged metric keeps it.
				labels["expected_response"] = "null"
			}
		}
		sm.Points = append(sm.Points, points(mapK6MetricName(base), typ, values, labels)...)
	}

	return sm, warnings, nil
}

// tagNamePattern is what Prometheus and VictoriaMetrics accept as a label
// name.
var tagNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// reservedLabels are label names that the adapter, the engine or a target
// provider sets on every point. A point label wins over a run label of the
// same name in the collectors, so a submetric tag with one of these names
// gets the prefix "tag_" instead of hiding the run label. Names that start
// with "fixture_" or "__" are reserved as well. Labels from a scenario's
// metadata.labels are not known here and are not protected.
var reservedLabels = map[string]bool{
	"type":       true,
	"stat":       true,
	"run_id":     true,
	"scenario":   true,
	"benchmark":  true,
	"service":    true,
	"iteration":  true,
	"project_id": true,
	"step":       true, // the engine sets it on every point (labelStepMetrics)
	// The stdout collector writes each point's labels over its own "name"
	// and "value" fields. k6 tags HTTP requests with "name" by default.
	"name":  true,
	"value": true,
}

// parseMetricName splits a k6 metric name such as "name{k1:v1,k2:v2}" into the
// base name and its tags. Each pair splits at its first ":", so a value can
// hold ":" (for example a URL). A tag name that collides with a reserved
// label gets the prefix "tag_"; a tag name that is not a valid label name is
// an error, and the caller skips the submetric.
func parseMetricName(name string) (string, map[string]string, error) {
	open := strings.IndexByte(name, '{')
	if open == -1 {
		return name, nil, nil
	}
	if !strings.HasSuffix(name, "}") {
		return "", nil, fmt.Errorf("no closing brace")
	}
	base := name[:open]
	inner := name[open+1 : len(name)-1]
	tags := map[string]string{}
	if strings.TrimSpace(inner) == "" {
		return base, tags, nil
	}
	for _, pair := range strings.Split(inner, ",") {
		k, v, ok := strings.Cut(pair, ":")
		if !ok {
			return "", nil, fmt.Errorf("tag %q has no value", pair)
		}
		k, v = strings.TrimSpace(k), unquote(strings.TrimSpace(v))
		if !tagNamePattern.MatchString(k) {
			return "", nil, fmt.Errorf("tag name %q is not a valid label name", k)
		}
		if reservedLabels[k] || strings.HasPrefix(k, "fixture_") || strings.HasPrefix(k, "__") {
			k = "tag_" + k
		}
		tags[k] = v
	}
	return base, tags, nil
}

// unquote removes one pair of matching double or single quotes. k6 accepts a
// quoted tag value in a threshold, such as 'm{op:"read"}', and keeps the
// quotes in the summary key.
func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

// metricType infers the k6 metric type from the value keys of the legacy
// summary format: a rate has passes and fails, a counter has exactly count and
// rate, a gauge has value without passes, and everything else is a trend. A
// trend never has the stat "rate", so a trend that reports only count is
// still a trend.
func metricType(values map[string]any) string {
	_, hasPasses := values["passes"]
	_, hasFails := values["fails"]
	_, hasCount := values["count"]
	_, hasRate := values["rate"]
	_, hasValue := values["value"]
	switch {
	case hasPasses && hasFails:
		return "rate"
	case hasCount && hasRate:
		return "counter"
	case hasValue:
		return "gauge"
	default:
		return "trend"
	}
}

// points emits the MetricPoints of one metric. The stat names match those of
// the earlier --new-machine-readable-summary parsing where both formats have
// the stat: a percentile "p(95)" becomes "p95", and a rate reports "rate",
// "matches" and "total".
func points(family, typ string, values map[string]any, labels map[string]string) []engine.MetricPoint {
	num := func(key string) (float64, bool) {
		v, ok := values[key].(float64)
		return v, ok
	}
	withStat := func(stat string, v float64) engine.MetricPoint {
		l := make(map[string]string, len(labels)+1)
		for k, val := range labels {
			l[k] = val
		}
		l["stat"] = stat
		return engine.MetricPoint{Family: family, Labels: l, Value: v}
	}

	switch typ {
	case "counter":
		if v, ok := num("count"); ok {
			return []engine.MetricPoint{{Family: family, Labels: labels, Value: v}}
		}
	case "gauge":
		if v, ok := num("value"); ok {
			return []engine.MetricPoint{{Family: family, Labels: labels, Value: v}}
		}
	case "rate":
		var pts []engine.MetricPoint
		passes, okP := num("passes")
		fails, okF := num("fails")
		if v, ok := num("value"); ok {
			pts = append(pts, withStat("rate", v))
		}
		if okP {
			pts = append(pts, withStat("matches", passes))
		}
		if okP && okF {
			pts = append(pts, withStat("total", passes+fails))
		}
		return pts
	case "trend":
		stats := make([]string, 0, len(values))
		for k := range values {
			stats = append(stats, k)
		}
		slices.Sort(stats)
		var pts []engine.MetricPoint
		for _, stat := range stats {
			// Non-numeric entries, such as the "thresholds" map, are not stats.
			if v, ok := num(stat); ok {
				pts = append(pts, withStat(normalizeStat(stat), v))
			}
		}
		return pts
	}
	return nil
}

// normalizeStat turns k6's percentile names "p(95)" and "p(99.9)" into "p95"
// and "p99.9", the form that the go-tpc adapter and the earlier k6 parsing
// use. Other stats keep their name.
func normalizeStat(stat string) string {
	if strings.HasPrefix(stat, "p(") && strings.HasSuffix(stat, ")") {
		return "p" + stat[2:len(stat)-1]
	}
	return stat
}

// mapK6MetricName converts k6 metric names to Prometheus-style metric family names.
func mapK6MetricName(k6Name string) string {
	return "k6_" + k6Name
}

// stopWait is how long execRun waits after ctx ends or k6 exits, before it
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
	if cmd.Process != nil {
		// os/exec kills only the k6 that it started. A child k6 can still run,
		// for example if it did not stop after SIGTERM, or if something killed
		// the parent k6. So kill the group. If no process of the group runs,
		// the kill does nothing.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return buf.Bytes(), err
}
