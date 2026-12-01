package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// The test starts the test binary again, once as usual and once with SIGHUP
// ignored, as nohup starts benchctl resume on a remote load driver.
func TestRunSignals_SIGHUPOnlyWhenNotIgnored(t *testing.T) {
	if os.Getenv("BENCHCTL_TEST_PRINT_RUN_SIGNALS") == "1" {
		fmt.Println(slices.Contains(runSignals(), os.Signal(syscall.SIGHUP)))
		os.Exit(0)
	}

	for _, tc := range []struct {
		name, trap, want string
	}{
		{"SIGHUP not ignored", "", "true"},
		{"SIGHUP ignored", `trap "" HUP; `, "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A shell cannot undo an ignore that it inherited, for example
			// when go test runs under nohup.
			if tc.want == "true" && signal.Ignored(syscall.SIGHUP) {
				t.Skip("SIGHUP is ignored in the test process")
			}
			script := tc.trap + `exec "$0" -test.run='^TestRunSignals_SIGHUPOnlyWhenNotIgnored$'`
			cmd := exec.Command("sh", "-c", script, os.Args[0])
			cmd.Env = append(os.Environ(), "BENCHCTL_TEST_PRINT_RUN_SIGNALS=1")
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("run test binary: %v", err)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Errorf("runSignals contains SIGHUP = %s, want %s", got, tc.want)
			}
		})
	}
}
