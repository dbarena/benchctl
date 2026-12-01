package k6

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dbarena/benchctl/internal/engine"
	"github.com/dbarena/benchctl/internal/schema"
)

func TestBuildCmd(t *testing.T) {
	prefix := []string{"run", "--summary-export", "summary.json", "--include-system-env-vars"}
	tests := []struct {
		name     string
		step     schema.SuiteStep
		wantTail []string
	}{
		{
			name:     "no step args",
			step:     schema.SuiteStep{Command: "test.js", Args: map[string]string{}},
			wantTail: []string{"test.js"},
		},
		{
			name: "step args in sorted order before the script",
			step: schema.SuiteStep{
				Command: "test.js",
				Args:    map[string]string{"vus": "10", "duration": "30s", "iterations": "5"},
			},
			wantTail: []string{"--duration", "30s", "--iterations", "5", "--vus", "10", "test.js"},
		},
		{
			name: "bare flag (empty value)",
			step: schema.SuiteStep{
				Command: "test.js",
				Args:    map[string]string{"no-connection-reuse": ""},
			},
			wantTail: []string{"--no-connection-reuse", "test.js"},
		},
		{
			name: "env args are not options",
			step: schema.SuiteStep{
				Command: "test.js",
				Args:    map[string]string{"env.profile": "p.json", "vus": "1"},
			},
			wantTail: []string{"--vus", "1", "test.js"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildCmd(tt.step)
			want := append(append([]string{}, prefix...), tt.wantTail...)
			if !slices.Equal(got, want) {
				t.Errorf("buildCmd() =\n  %v\nwant\n  %v", got, want)
			}
		})
	}
}

func TestVersionInfo_ReportsPins(t *testing.T) {
	info := New().VersionInfo(context.Background())
	want := map[string]string{
		"k6_version":                         "v2.4.0",
		"k6_xk6_sql_version":                 "v1.2.4",
		"k6_xk6_sql_driver_postgres_version": "v0.3.3",
	}
	if !maps.Equal(info, want) {
		t.Errorf("VersionInfo = %v, want %v", info, want)
	}
}

// mise run install-k6, the remote load driver and the README must name the
// pinned k6 release. Otherwise every k6 step uses a k6 binary from Grafana's build
// service, also for scripts without extensions.
func TestK6PinMatchesInstallers(t *testing.T) {
	var k6 string
	for _, p := range pins {
		if p.dependency == "k6" {
			k6 = p.version
		}
	}
	for file, want := range map[string]string{
		"../../../mise.toml":                             "\nK6_VERSION=" + k6 + "\n",
		"../../../deployments/ec2/loaddriver-k6/main.tf": " K6_VERSION=" + k6 + "\n",
		"../../../README.md":                             "Install k6 " + k6 + ".",
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), want) {
			t.Errorf("%s lacks %q; keep it equal to the k6 pin", file, strings.TrimSpace(want))
		}
	}
}

func TestBuildEnv(t *testing.T) {
	outputs := engine.Outputs{
		"password":            "s3cret",
		"host":                "db.example.com",
		"api_url_abc":         "https://abc.example.com",
		"projects_manifest":   "/tmp/run/projects.jsonl",
		"BASE_URI":            "https://example.com",
		"value_has_equals_ok": "a=b",
	}
	want := []string{
		"BASE_URI=https://example.com",
		"api_url_abc=https://abc.example.com",
		"host=db.example.com",
		"password=s3cret",
		"projects_manifest=/tmp/run/projects.jsonl",
		"value_has_equals_ok=a=b",
	}
	if got := buildEnv(outputs); !slices.Equal(got, want) {
		t.Errorf("buildEnv() =\n  %v\nwant\n  %v", got, want)
	}
}

// TestRun_PassesEnv checks that Run gives the target outputs and the
// dependencies manifest to the runner as environment variables. The manifest
// comes last, so that it takes precedence over an output of the same name.
func TestRun_PassesEnv(t *testing.T) {
	t.Chdir(t.TempDir())
	var gotEnv []string
	var gotName string
	adapter := newWithRunner(func(_ context.Context, _ io.Writer, env []string, name string, _ ...string) ([]byte, error) {
		gotEnv, gotName = env, name
		return nil, os.WriteFile("summary.json", []byte(`{"metrics":{}}`), 0o644)
	})
	outputs := engine.Outputs{"host": "db.example.com", "password": "s3cret"}
	if _, err := adapter.Run(context.Background(), outputs, schema.SuiteStep{Command: "test.js"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gotName != "k6" {
		t.Errorf("ran %q, want k6", gotName)
	}
	want := []string{
		"host=db.example.com",
		"password=s3cret",
		`K6_DEPENDENCIES_MANIFEST={"k6":"=2.4.0","k6/x/sql":"=1.2.4","k6/x/sql/driver/postgres":"=0.3.3"}`,
	}
	if !slices.Equal(gotEnv, want) {
		t.Errorf("env = %v, want %v", gotEnv, want)
	}
}

// TestRun_PassesStepEnv checks that the env. argument "env.NAME" becomes the
// environment variable NAME. It comes after the target outputs, so that it
// takes precedence over an output of the same name, and before the
// dependencies manifest.
func TestRun_PassesStepEnv(t *testing.T) {
	t.Chdir(t.TempDir())
	var gotEnv, gotArgs []string
	adapter := newWithRunner(func(_ context.Context, _ io.Writer, env []string, _ string, args ...string) ([]byte, error) {
		gotEnv, gotArgs = env, args
		return nil, os.WriteFile("summary.json", []byte(`{"metrics":{}}`), 0o644)
	})
	outputs := engine.Outputs{"host": "db.example.com", "profile": "from-outputs"}
	step := schema.SuiteStep{
		Command: "test.js",
		Args:    map[string]string{"env.settle_minutes": "60", "env.profile": "profiles/n550-typical.json", "env.empty": ""},
	}
	if _, err := adapter.Run(context.Background(), outputs, step); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{
		"host=db.example.com",
		"profile=from-outputs",
		"empty=",
		"profile=profiles/n550-typical.json",
		"settle_minutes=60",
		`K6_DEPENDENCIES_MANIFEST={"k6":"=2.4.0","k6/x/sql":"=1.2.4","k6/x/sql/driver/postgres":"=0.3.3"}`,
	}
	if !slices.Equal(gotEnv, want) {
		t.Errorf("env =\n  %v\nwant\n  %v", gotEnv, want)
	}
	for _, a := range gotArgs {
		if strings.Contains(a, "n550-typical") {
			t.Errorf("k6 command line %v holds the value of an env arg", gotArgs)
		}
	}
}

func TestRun_RejectsInvalidEnvArg(t *testing.T) {
	for _, key := range []string{"env.", "env.a=b"} {
		t.Run(key, func(t *testing.T) {
			t.Chdir(t.TempDir())
			ran := false
			adapter := newWithRunner(func(context.Context, io.Writer, []string, string, ...string) ([]byte, error) {
				ran = true
				return nil, nil
			})
			step := schema.SuiteStep{Command: "test.js", Args: map[string]string{key: "x"}}
			_, err := adapter.Run(context.Background(), nil, step)
			if err == nil || !strings.Contains(err.Error(), strconv.Quote(key)) {
				t.Errorf("Run with arg %q: error %v, want an error that names the arg", key, err)
			}
			if ran {
				t.Errorf("Run with arg %q started k6", key)
			}
		})
	}
}

// TestExecRun_EnvOverridesInherited runs a real child process: it gets the
// parent's environment plus env, and a pair in env takes precedence over an
// inherited variable of the same name.
func TestExecRun_EnvOverridesInherited(t *testing.T) {
	t.Setenv("host", "inherited")
	t.Setenv("BENCHCTL_K6_TEST_INHERITED", "kept")
	out, err := execRun(context.Background(), io.Discard, []string{"host=from-outputs"},
		"sh", "-c", `printf '%s %s' "$host" "$BENCHCTL_K6_TEST_INHERITED"`)
	if err != nil {
		t.Fatalf("execRun: %v (output %q)", err, out)
	}
	if got, want := string(out), "from-outputs kept"; got != want {
		t.Errorf("child saw %q, want %q", got, want)
	}
}

func TestMapK6MetricName(t *testing.T) {
	tests := []struct {
		k6Name string
		want   string
	}{
		{"http_reqs", "k6_http_reqs"},
		{"http_req_duration", "k6_http_req_duration"},
		{"vus", "k6_vus"},
		{"iterations", "k6_iterations"},
	}

	for _, tt := range tests {
		t.Run(tt.k6Name, func(t *testing.T) {
			got := mapK6MetricName(tt.k6Name)
			if got != tt.want {
				t.Errorf("mapK6MetricName(%q) = %q, want %q", tt.k6Name, got, tt.want)
			}
		})
	}
}

// findPoint returns the point of family whose labels are exactly want, or nil.
func findPoint(pts []engine.MetricPoint, family string, want map[string]string) *engine.MetricPoint {
	for i, p := range pts {
		if p.Family != family {
			continue
		}
		match := len(p.Labels) == len(want)
		for k, v := range want {
			if p.Labels[k] != v {
				match = false
			}
		}
		if match {
			return &pts[i]
		}
	}
	return nil
}

// TestExtractMetrics_RealSummary parses a summary that k6 v2.4.0 wrote with
// --summary-export and --summary-trend-stats avg,min,med,max,p(90),p(95),p(99),count
// (testdata/summary_k6_v2.4.0.json).
func TestExtractMetrics_RealSummary(t *testing.T) {
	data, err := os.ReadFile("testdata/summary_k6_v2.4.0.json")
	if err != nil {
		t.Fatal(err)
	}
	var summary map[string]any
	if err := json.Unmarshal(data, &summary); err != nil {
		t.Fatal(err)
	}
	sm, warnings, err := extractMetrics(summary)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}

	tests := []struct {
		name   string
		family string
		labels map[string]string
		value  float64 // checked when >= 0
	}{
		{"untagged trend keeps expected_response=null", "k6_http_req_duration",
			map[string]string{"type": "trend", "stat": "p99", "expected_response": "null"}, -1},
		{"expected_response tag", "k6_http_req_duration",
			map[string]string{"type": "trend", "stat": "p95", "expected_response": "true"}, -1},
		{"custom trend with two tags", "k6_sql_req_duration",
			map[string]string{"type": "trend", "stat": "p99", "tier": "light", "op": "read"}, 5},
		{"count stat of a trend", "k6_sql_req_duration",
			map[string]string{"type": "trend", "stat": "count", "tier": "light", "op": "read"}, 3},
		{"reserved tag name gets prefix", "k6_sql_req_duration",
			map[string]string{"type": "trend", "stat": "med", "phase": "measure", "tag_stat": "x"}, 5},
		{"value with colons", "k6_sql_req_duration",
			map[string]string{"type": "trend", "stat": "max", "url": "http://a.b/c?x=1"}, 5},
		{"counter", "k6_iterations", map[string]string{"type": "counter"}, 3},
		{"rate value", "k6_sql_req_failed",
			map[string]string{"type": "rate", "stat": "rate", "tier": "light"}, -1},
		{"rate matches", "k6_sql_req_failed",
			map[string]string{"type": "rate", "stat": "matches", "tier": "light"}, 1},
		{"rate total", "k6_sql_req_failed",
			map[string]string{"type": "rate", "stat": "total", "tier": "light"}, 3},
		{"untagged rate", "k6_checks",
			map[string]string{"type": "rate", "stat": "total"}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := findPoint(sm.Points, tt.family, tt.labels)
			if p == nil {
				t.Fatalf("no point %s%v", tt.family, tt.labels)
			}
			if tt.value >= 0 && p.Value != tt.value {
				t.Errorf("value = %v, want %v", p.Value, tt.value)
			}
		})
	}

	for _, p := range sm.Points {
		if strings.ContainsAny(p.Family, "{}:") {
			t.Errorf("family %q holds tag syntax", p.Family)
		}
		if p.Labels["stat"] == "thresholds" {
			t.Errorf("thresholds map emitted as a stat: %v", p)
		}
	}
}

func TestExtractMetrics_Gauge(t *testing.T) {
	summary := map[string]any{"metrics": map[string]any{
		"vus": map[string]any{"value": float64(10), "min": float64(1), "max": float64(10)},
	}}
	sm, _, err := extractMetrics(summary)
	if err != nil {
		t.Fatal(err)
	}
	if p := findPoint(sm.Points, "k6_vus", map[string]string{"type": "gauge"}); p == nil || p.Value != 10 {
		t.Errorf("vus gauge = %v, want one point with value 10", sm.Points)
	}
}

func TestExtractMetrics_InvalidTagNameSkipsSubmetric(t *testing.T) {
	summary := map[string]any{"metrics": map[string]any{
		"sql_req_duration{bad-name:x}": map[string]any{"med": float64(1)},
		"sql_req_duration{tier:light}": map[string]any{"med": float64(2)},
	}}
	sm, warnings, err := extractMetrics(summary)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "bad-name") {
		t.Errorf("warnings = %v, want one about bad-name", warnings)
	}
	if len(sm.Points) != 1 || sm.Points[0].Labels["tier"] != "light" {
		t.Errorf("points = %v, want only the tier=light point", sm.Points)
	}
}

func TestParseMetricName(t *testing.T) {
	tests := []struct {
		name     string
		wantBase string
		wantTags map[string]string
		wantErr  bool
	}{
		{"http_reqs", "http_reqs", nil, false},
		{"http_req_duration{expected_response:true}", "http_req_duration", map[string]string{"expected_response": "true"}, false},
		{"m{tier:light,op:read}", "m", map[string]string{"tier": "light", "op": "read"}, false},
		{"m{ tier: light }", "m", map[string]string{"tier": "light"}, false},
		{"m{url:http://x:8080/a}", "m", map[string]string{"url": "http://x:8080/a"}, false},
		{"m{group:::setup}", "m", map[string]string{"group": "::setup"}, false},
		{"m{stat:x,type:y,run_id:z,step:s}", "m", map[string]string{"tag_stat": "x", "tag_type": "y", "tag_run_id": "z", "tag_step": "s"}, false},
		{"m{fixture_clients:4,__name__:n}", "m", map[string]string{"tag_fixture_clients": "4", "tag___name__": "n"}, false},
		{"m{name:checkout,value:v}", "m", map[string]string{"tag_name": "checkout", "tag_value": "v"}, false},
		{`m{op:"read"}`, "m", map[string]string{"op": "read"}, false},
		{"m{phase:'x', tier: \"light\" }", "m", map[string]string{"phase": "x", "tier": "light"}, false},
		{`m{op:"read'}`, "m", map[string]string{"op": `"read'`}, false},
		{"m{}", "m", map[string]string{}, false},
		{"m{tier}", "", nil, true},
		{"m{1tier:x}", "", nil, true},
		{"m{tier:x", "", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, tags, err := parseMetricName(tt.name)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if base != tt.wantBase || !maps.Equal(tags, tt.wantTags) {
				t.Errorf("parseMetricName(%q) = %q, %v; want %q, %v", tt.name, base, tags, tt.wantBase, tt.wantTags)
			}
		})
	}
}

func TestNormalizeStat(t *testing.T) {
	for in, want := range map[string]string{"p(95)": "p95", "p(99.9)": "p99.9", "med": "med", "count": "count"} {
		if got := normalizeStat(in); got != want {
			t.Errorf("normalizeStat(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestExtractMetrics_NewFormatIsError uses the top-level layout of the k6 new
// machine-readable summary: metadata, config and results.metrics as an array.
func TestExtractMetrics_NewFormatIsError(t *testing.T) {
	summary := map[string]any{
		"metadata": map[string]any{"k6_version": "v2.4.0"},
		"config":   map[string]any{"execution": "local"},
		"results": map[string]any{"metrics": []any{
			map[string]any{"name": "iterations", "type": "counter", "values": map[string]any{"count": float64(3)}},
		}},
	}
	_, _, err := extractMetrics(summary)
	if err == nil || !strings.Contains(err.Error(), "new machine-readable summary") {
		t.Errorf("err = %v, want an error about the new machine-readable summary", err)
	}
}

func TestExtractMetrics_EmptyMetricsIsNotError(t *testing.T) {
	sm, _, err := extractMetrics(map[string]any{"metrics": map[string]any{}})
	if err != nil {
		t.Errorf("err = %v, want nil", err)
	}
	if len(sm.Points) != 0 {
		t.Errorf("points = %v, want none", sm.Points)
	}
}

// For a script with extensions, k6 runs a second k6 as its child process and
// does not send signals on to it. When ctx ends, execRun must stop the child
// too. Otherwise the child keeps the output pipe open, and execRun waits until
// the child ends.
func TestExecRun_CancelStopsChildProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	// Like the parent k6, the shell ignores SIGTERM and waits for its child.
	script := `sleep 30 & trap "" TERM; wait`
	start := time.Now()
	_, err := execRun(ctx, io.Discard, nil, "sh", "-c", script)
	if err == nil {
		t.Error("execRun returned no error after ctx ended")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("execRun returned after %v, want shortly after ctx ended", elapsed)
	}
}

// If a child process does not stop after SIGTERM, execRun kills it after
// stopWait.
func TestExecRun_CancelKillsChildAfterStopWait(t *testing.T) {
	old := stopWait
	stopWait = 200 * time.Millisecond
	t.Cleanup(func() { stopWait = old })

	// The timeout only prevents a hang if the shell prints no PID.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The shell and the child ignore SIGTERM. The shell prints the PID of the
	// child and waits for it. ctx ends when the PID is in the output, so the
	// child surely runs when the SIGTERM arrives.
	script := `trap "" TERM; (exec sleep 30) & echo $!; wait`
	out, _ := execRun(ctx, &cancelOnNumber{cancel: cancel}, nil, "sh", "-c", script)
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("parse child PID from %q: %v", out, err)
	}
	requireStopped(t, pid)
}

// If k6 exits while its child k6 still runs, for example because something
// killed the parent k6, execRun must stop the child. Otherwise the child can
// still run during the next step.
func TestExecRun_KillsChildAfterParentExits(t *testing.T) {
	old := stopWait
	stopWait = 200 * time.Millisecond
	t.Cleanup(func() { stopWait = old })

	// The shell prints the PID of its child and exits with code 0. The child
	// keeps the output pipe open, so execRun returns after stopWait.
	out, err := execRun(context.Background(), io.Discard, nil, "sh", "-c", `(exec sleep 30) & echo $!`)
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Errorf("execRun error = %v, want %v", err, exec.ErrWaitDelay)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("parse child PID from %q: %v", out, err)
	}
	requireStopped(t, pid)
}

// requireStopped fails the test if the process pid does not stop within 5s.
// The init process removes a killed child shortly after the kill, so it polls.
func requireStopped(t *testing.T, pid int) {
	t.Helper()
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("child process %d still runs after execRun returned", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// cancelOnNumber calls cancel when a written line is a number.
type cancelOnNumber struct {
	buf    bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelOnNumber) Write(p []byte) (int, error) {
	w.buf.Write(p)
	for _, line := range strings.Split(w.buf.String(), "\n") {
		if _, err := strconv.Atoi(strings.TrimSpace(line)); err == nil {
			w.cancel()
		}
	}
	return len(p), nil
}
