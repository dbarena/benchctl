package shell_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/dbarena/benchctl/internal/adapters/shell"
	"github.com/dbarena/benchctl/internal/engine"
	"github.com/dbarena/benchctl/internal/schema"
)

func TestShellAdapter_Run_Echo(t *testing.T) {
	var buf bytes.Buffer
	a := shell.NewWithWriter(&buf)
	step := schema.SuiteStep{
		Name: "echo-step",
		Type: "shell",
		Args: map[string]string{"command": "echo hello"},
	}
	metrics, err := a.Run(context.Background(), engine.Outputs{}, step)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(metrics) != 0 {
		t.Errorf("len(metrics) = %d, want 0", len(metrics))
	}
	if !strings.Contains(buf.String(), "hello") {
		t.Errorf("output %q should contain hello", buf.String())
	}
}

func TestShellAdapter_Run_MissingCommand(t *testing.T) {
	a := shell.New()
	step := schema.SuiteStep{Name: "no-cmd", Type: "shell", Args: map[string]string{}}
	_, err := a.Run(context.Background(), nil, step)
	if err == nil {
		t.Fatal("expected error for missing args.command, got nil")
	}
}

func TestShellAdapter_Run_ExitFailure(t *testing.T) {
	a := shell.New()
	step := schema.SuiteStep{
		Name: "fail",
		Type: "shell",
		Args: map[string]string{"command": "exit 1"},
	}
	_, err := a.Run(context.Background(), nil, step)
	if err == nil {
		t.Fatal("expected error for exit 1, got nil")
	}
}

// runCommand runs command as a shell step with the given target outputs and
// returns what the command printed.
func runCommand(t *testing.T, outputs engine.Outputs, command string) string {
	t.Helper()
	var buf bytes.Buffer
	a := shell.NewWithWriter(&buf)
	step := schema.SuiteStep{Name: "env-step", Type: "shell", Args: map[string]string{"command": command}}
	if _, err := a.Run(context.Background(), outputs, step); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return buf.String()
}

func TestShellAdapter_Run_OutputsInEnv(t *testing.T) {
	outputs := engine.Outputs{
		"host":            "db.example.com",
		"password":        "p@ss word$1",
		"service.db.host": "svc.example.com",
		"project_refs":    "abcd,efgh",
		"api_url_abcd":    "https://abcd.example.com",
		"api_url_efgh":    "https://efgh.example.com",
	}
	// The loop reads api_url_<ref> for each ref in project_refs, which a
	// {{ target.outputs.<key> }} template cannot do.
	command := `echo "host=$TARGET_OUTPUT_host password=$TARGET_OUTPUT_password svc=$TARGET_OUTPUT_service_db_host"
for ref in $(echo "$TARGET_OUTPUT_project_refs" | tr , ' '); do
  eval "echo $ref=\$TARGET_OUTPUT_api_url_$ref"
done`
	got := runCommand(t, outputs, command)
	want := "host=db.example.com password=p@ss word$1 svc=svc.example.com\n" +
		"abcd=https://abcd.example.com\n" +
		"efgh=https://efgh.example.com\n"
	if got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestShellAdapter_Run_InheritsProcessEnv(t *testing.T) {
	t.Setenv("BENCHCTL_SHELL_TEST_VAR", "inherited")
	got := runCommand(t, engine.Outputs{"host": "db.example.com"}, `echo "$BENCHCTL_SHELL_TEST_VAR $TARGET_OUTPUT_host"`)
	if got != "inherited db.example.com\n" {
		t.Errorf("output = %q, want the inherited variable and the output", got)
	}
}

func TestShellAdapter_Run_OutputsDoNotChangeOtherVariables(t *testing.T) {
	t.Setenv("USER", "operator")
	outputs := engine.Outputs{"USER": "postgres", "PATH": "/nowhere", "1st": "digit", "a=b": "equals"}
	got := runCommand(t, outputs, `echo "$USER $TARGET_OUTPUT_USER $TARGET_OUTPUT_1st $TARGET_OUTPUT_a_b"; echo ok | cat`)
	want := "operator postgres digit equals\nok\n"
	if got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestShellAdapter_Run_InvalidOutputNames(t *testing.T) {
	tests := []struct {
		name    string
		outputs engine.Outputs
		wantErr string
	}{
		{"empty name", engine.Outputs{"": "x"}, "empty name"},
		{"collision", engine.Outputs{"service.db": "x", "service_db": "y"}, `"service.db" and "service_db"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			a := shell.NewWithWriter(&buf)
			step := schema.SuiteStep{Name: "env-step", Type: "shell", Args: map[string]string{"command": "echo should-not-run"}}
			_, err := a.Run(context.Background(), tt.outputs, step)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Run error = %v, want it to contain %q", err, tt.wantErr)
			}
			if buf.Len() != 0 {
				t.Errorf("command ran, output = %q", buf.String())
			}
		})
	}
}
