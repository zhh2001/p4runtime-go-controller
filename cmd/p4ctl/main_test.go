package main

import (
	"bytes"
	"context"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMainProcess(t *testing.T) {
	if os.Getenv("P4CTL_TEST_MAIN") == "1" {
		os.Args = append([]string{"p4ctl"}, flag.Args()...)
		version, commit, date = "v1.2.3", "abcdef0", "2026-01-01"
		main()
		os.Exit(0)
	}

	bin, err := os.Executable()
	require.NoError(t, err)
	settings := filepath.Join(t.TempDir(), "settings.yaml")
	require.NoError(t, os.WriteFile(settings, []byte("{}\n"), 0o600))
	for _, tc := range []struct {
		name           string
		args           []string
		code           int
		stdout, stderr string
	}{
		{"version", []string{"version"}, 0, "p4ctl v1.2.3 (abcdef0, 2026-01-01)\n", ""},
		{"missing required flag", []string{"register", "read"}, 1, "", "Error: --name is required\n"},
		{"unknown flag", []string{"--not-a-flag"}, 1, "", "Error: unknown flag: --not-a-flag\n"},
		{"unknown command", []string{"not-a-command"}, 1, "", "Error: unknown command \"not-a-command\" for \"p4ctl\"\nRun 'p4ctl --help' for usage.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			args := []string{"-test.run=^TestMainProcess$", "--", "--config-file", settings}
			cmd := exec.CommandContext(ctx, bin, append(args, tc.args...)...)
			for _, env := range os.Environ() {
				if !strings.HasPrefix(env, "P4CTL_") {
					cmd.Env = append(cmd.Env, env)
				}
			}
			cmd.Env = append(cmd.Env, "P4CTL_TEST_MAIN=1")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if tc.code == 0 {
				require.NoError(t, err, "%s", stderr.String())
			} else {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit)
				require.Equal(t, tc.code, exit.ExitCode())
			}
			require.Equal(t, tc.stdout, stdout.String())
			require.Equal(t, tc.stderr, stderr.String())
		})
	}
}
