package engine_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbarena/benchctl/internal/engine"
	"github.com/dbarena/benchctl/internal/runstate"
	"github.com/dbarena/benchctl/internal/schema"
)

// markerCheckingTarget records whether the file at marker existed when
// Provision ran, to show that the before-provision command ran first.
type markerCheckingTarget struct {
	stubTarget
	marker       string
	markerExists bool
}

func (m *markerCheckingTarget) Provision(ctx context.Context, runID string, cfg map[string]any) (engine.Outputs, error) {
	_, err := os.Stat(m.marker)
	m.markerExists = err == nil
	return m.stubTarget.Provision(ctx, runID, cfg)
}

func TestBeforeProvision_RunsFirstInScenarioDirWithResolvedInputs(t *testing.T) {
	dir := t.TempDir()
	var calls []string
	target := &markerCheckingTarget{stubTarget: stubTarget{calls: &calls}, marker: filepath.Join(dir, "profile-10.json")}
	r := makeRunner(&calls)
	r.Target = target
	r.ScenarioPath = filepath.Join(dir, "scenario.yaml")

	s := minimalScenario()
	s.BeforeProvision = `echo generated > profile-{{ inputs.warehouses }}.json`
	if err := r.Run(context.Background(), s, schema.ResolvedInputs{"warehouses": int64(10)}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !target.markerExists {
		t.Error("profile-10.json did not exist when the target was provisioned: command ran late, in another directory or without the resolved input")
	}
}

// The command echoes computed values, so the output check cannot match the
// resolved command that benchctl prints. The failing line is not the last
// line, so the run fails only if the script runs with "sh -e".
func TestBeforeProvision_FailureStopsRun(t *testing.T) {
	var calls []string
	var out bytes.Buffer
	store := newMemStore()
	r := makeRunner(&calls)
	r.Out = &out
	r.Store = store
	r.RunID = "before-provision-fails"
	r.ScenarioPath = filepath.Join(t.TempDir(), "scenario.yaml")

	s := minimalScenario()
	s.BeforeProvision = "echo stdout-$((1+1))\necho stderr-$((2+1)) >&2\nfalse\ntrue\n"
	err := r.Run(context.Background(), s, schema.ResolvedInputs{"warehouses": int64(10)})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "before-provision") || !strings.Contains(err.Error(), "exit status 1") {
		t.Errorf("error %q should name before-provision and the exit status", err)
	}
	for _, want := range []string{"stdout-2", "stderr-3"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q does not contain %q", out.String(), want)
		}
	}
	if len(calls) != 0 {
		t.Errorf("calls = %v, want none: nothing may be provisioned or torn down", calls)
	}
	st, loadErr := store.Load("before-provision-fails")
	if loadErr != nil {
		t.Fatalf("Load run state: %v", loadErr)
	}
	if !strings.Contains(st.Error, "before-provision") {
		t.Errorf("run state error = %q, want it to name before-provision", st.Error)
	}
}

func TestRunAsync_BeforeProvisionFailureStopsRun(t *testing.T) {
	var calls []string
	store := newMemStore()
	r := newAsyncRunner(&calls, store)
	r.RunID = "async-before-provision-fails"
	r.ScenarioPath = filepath.Join(t.TempDir(), "scenario.yaml")

	s := asyncScenario()
	s.BeforeProvision = "exit 1"
	_, err := r.RunAsync(context.Background(), s, schema.ResolvedInputs{"warehouses": int64(10)})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "before-provision") {
		t.Errorf("error %q should name before-provision", err)
	}
	if len(calls) != 0 {
		t.Errorf("calls = %v, want none: nothing may be provisioned or torn down", calls)
	}
	st, loadErr := store.Load("async-before-provision-fails")
	if loadErr != nil {
		t.Fatalf("Load run state: %v", loadErr)
	}
	if !strings.Contains(st.Error, "before-provision") {
		t.Errorf("run state error = %q, want it to name before-provision", st.Error)
	}
}

// Resume continues a run on the driver after the handoff, so it must not run
// the before-provision command again.
func TestResume_DoesNotRunBeforeProvision(t *testing.T) {
	var calls []string
	store := newMemStore()
	runID := "resume-skips-before-provision"
	if err := store.Create(runstate.NewState(runID, "test", "", map[string]any{"warehouses": int64(10)})); err != nil {
		t.Fatalf("Create: %v", err)
	}
	r := makeRunner(&calls)
	r.Store = store
	r.ScenarioPath = filepath.Join(t.TempDir(), "scenario.yaml")
	loaded, err := store.Load(runID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	s := minimalScenario()
	s.BeforeProvision = "exit 1"
	if err := r.Resume(context.Background(), s, loaded); err != nil {
		t.Fatalf("Resume: %v", err)
	}
}

func TestRunAsync_BeforeProvisionRunsFirst(t *testing.T) {
	dir := t.TempDir()
	var calls []string
	target := &markerCheckingTarget{stubTarget: stubTarget{calls: &calls}, marker: filepath.Join(dir, "generated.json")}
	r := newAsyncRunner(&calls, newMemStore())
	r.Target = target
	r.ScenarioPath = filepath.Join(dir, "scenario.yaml")

	s := asyncScenario()
	s.BeforeProvision = `echo generated > generated.json`
	if _, err := r.RunAsync(context.Background(), s, schema.ResolvedInputs{"warehouses": int64(10)}); err != nil {
		t.Fatalf("RunAsync: %v", err)
	}
	if !target.markerExists {
		t.Error("generated.json did not exist when the target was provisioned")
	}
}
