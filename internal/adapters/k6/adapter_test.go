package k6

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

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

// TestRun_PassesOutputsAsEnv checks that Run gives the target outputs to the
// runner as environment variables.
func TestRun_PassesOutputsAsEnv(t *testing.T) {
	t.Chdir(t.TempDir())
	var gotEnv []string
	adapter := newWithRunner(func(_ context.Context, _ io.Writer, env []string, _ string, _ ...string) ([]byte, error) {
		gotEnv = env
		return nil, os.WriteFile("summary.json", []byte(`{"metrics":{}}`), 0o644)
	})
	outputs := engine.Outputs{"host": "db.example.com", "password": "s3cret"}
	if _, err := adapter.Run(context.Background(), outputs, schema.SuiteStep{Command: "test.js"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := []string{"host=db.example.com", "password=s3cret"}; !slices.Equal(gotEnv, want) {
		t.Errorf("env = %v, want %v", gotEnv, want)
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

func TestVersionInfo_Success(t *testing.T) {
	const sample = `{"commit":"devel","go_arch":"arm64","go_os":"darwin","go_version":"go1.26.5","version":"v2.2.0"}`
	adapter := newWithRunner(func(_ context.Context, _ io.Writer, _ []string, _ string, _ ...string) ([]byte, error) {
		return []byte(sample), nil
	})
	info := adapter.VersionInfo(context.Background())
	if got := info["k6_version"]; got != "v2.2.0" {
		t.Errorf("k6_version = %q, want v2.2.0", got)
	}
}

func TestVersionInfo_Failure(t *testing.T) {
	adapter := newWithRunner(func(_ context.Context, _ io.Writer, _ []string, _ string, _ ...string) ([]byte, error) {
		return []byte("error output"), errors.New("exit 1")
	})
	if info := adapter.VersionInfo(context.Background()); info != nil {
		t.Errorf("VersionInfo = %v, want nil", info)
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
