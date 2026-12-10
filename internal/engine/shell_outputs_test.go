package engine_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/dbarena/benchctl/internal/adapters/shell"
	"github.com/dbarena/benchctl/internal/engine"
	"github.com/dbarena/benchctl/internal/schema"
)

// TestRun_ShellStepReadsTargetOutputs runs a real shell adapter through the
// runner and checks that the outputs of the target provision reach the
// command as TARGET_OUTPUT_ variables, including an output with a dot in its
// name.
func TestRun_ShellStepReadsTargetOutputs(t *testing.T) {
	t.Chdir(t.TempDir())
	var calls []string
	var out bytes.Buffer
	r := engine.Runner{
		Target: &stubTarget{calls: &calls, provisionOutputs: engine.Outputs{
			"host":            "db.example.com",
			"service.db.host": "svc.example.com",
		}},
		Driver:    &stubDriver{calls: &calls},
		Workloads: map[string]engine.WorkloadAdapter{"shell": shell.NewWithWriter(&out)},
		Collector: &stubCollector{calls: &calls},
		Store:     newMemStore(),
	}
	s := minimalScenario()
	s.Suite = schema.Suite{
		Benchmarks: []schema.SuiteEntry{{
			Name: "bench",
			Steps: []schema.SuiteStep{{
				Name: "print",
				Type: "shell",
				Args: map[string]string{"command": `echo "$TARGET_OUTPUT_host $TARGET_OUTPUT_service_db_host"`},
			}},
		}},
	}

	if err := r.Run(context.Background(), s, schema.ResolvedInputs{"warehouses": int64(10)}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := out.String(), "db.example.com svc.example.com\n"; got != want {
		t.Errorf("command output = %q, want %q", got, want)
	}
}
