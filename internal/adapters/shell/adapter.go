// Package shell implements a WorkloadAdapter that runs a local shell command.
package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"

	"github.com/dbarena/benchctl/internal/engine"
	"github.com/dbarena/benchctl/internal/schema"
)

// Adapter implements engine.WorkloadAdapter by running args["command"] via
// "sh -c" on the local machine, with the target outputs in the environment
// of the command. It returns empty Metrics.
type Adapter struct {
	out io.Writer
}

// New returns an Adapter that writes command output to os.Stdout.
func New() *Adapter { return &Adapter{out: os.Stdout} }

// NewWithWriter returns an Adapter that writes command output to w, for testing.
func NewWithWriter(w io.Writer) *Adapter { return &Adapter{out: w} }

// Run executes args["command"] via "sh -c" on the local machine, streaming
// output to the adapter's writer. The command gets the environment of
// benchctl plus the target outputs (see outputEnv). Returns empty Metrics on
// success.
func (a *Adapter) Run(ctx context.Context, outputs engine.Outputs, step schema.SuiteStep) (engine.Metrics, error) {
	cmd := step.Args["command"]
	if cmd == "" {
		return nil, fmt.Errorf("shell step %q: args.command is required", step.Name)
	}
	env, err := outputEnv(outputs)
	if err != nil {
		return nil, fmt.Errorf("shell step %q: %w", step.Name, err)
	}
	c := exec.CommandContext(ctx, "sh", "-c", cmd)
	// exec uses the last value of a duplicate key, so an output takes
	// precedence over an inherited variable of the same name.
	c.Env = append(os.Environ(), env...)
	c.Stdout = a.out
	c.Stderr = a.out
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("shell step %q: %w", step.Name, err)
	}
	return engine.Metrics{}, nil
}

// envPrefix starts the name of every variable that outputEnv sets.
const envPrefix = "TARGET_OUTPUT_"

// invalidNameChars matches each character that a POSIX shell does not accept
// in a variable name.
var invalidNameChars = regexp.MustCompile(`[^A-Za-z0-9_]`)

// outputEnv returns the target outputs as KEY=VALUE pairs, sorted by output
// name. The command reads them as shell variables. The variable name is
// TARGET_OUTPUT_ plus the output name, with each character that a shell does
// not accept in a name replaced by "_".
//
// For example:
//
//	host            -> $TARGET_OUTPUT_host
//	service.db.host -> $TARGET_OUTPUT_service_db_host
//	api_url_<ref>   -> $TARGET_OUTPUT_api_url_<ref>
//
// The prefix keeps every name valid, so an output never sets a variable that
// the shell or the command reads, such as PATH or HOME. An output whose name
// is empty, or two outputs that map to the same variable, is an error, so the
// command never reads a wrong value. The outputs stay off the command line,
// so secrets such as the password do not show in the process list.
func outputEnv(outputs engine.Outputs) ([]string, error) {
	env := make([]string, 0, len(outputs))
	source := make(map[string]string, len(outputs))
	for _, k := range slices.Sorted(maps.Keys(outputs)) {
		if k == "" {
			return nil, errors.New("a target output has an empty name")
		}
		name := envPrefix + invalidNameChars.ReplaceAllString(k, "_")
		if prev, ok := source[name]; ok {
			return nil, fmt.Errorf("target outputs %q and %q both map to $%s", prev, k, name)
		}
		source[name] = k
		env = append(env, name+"="+outputs[k])
	}
	return env, nil
}
