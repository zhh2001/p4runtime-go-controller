//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/zhh2001/p4runtime-go-controller/v2/client"
	"github.com/zhh2001/p4runtime-go-controller/v2/register"
)

func TestBMv2_RegisterCLIRead(t *testing.T) {
	bin := os.Getenv("P4RT_CLI_BIN")
	if bin == "" {
		t.Skip("P4RT_CLI_BIN unset")
	}
	p := resourcePipeline(t)
	def, ok := p.Register("state")
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	c, err := client.Dial(ctx, targetAddr(), client.WithDeviceID(1), client.WithElectionID(client.ElectionID{Low: 1}), client.WithInsecure())
	require.NoError(t, err)
	defer c.Close()
	_, err = c.SetPipeline(ctx, p, client.SetPipelineOptions{})
	require.NoError(t, err)
	r, err := register.NewReader(c, p)
	require.NoError(t, err)
	for i, value := range [][]byte{{42}, {0}, {1, 0}, {1, 255}} {
		require.NoError(t, r.Write(ctx, "state", int64(i), value))
	}
	// Release the primary session before the CLI arbitrates.
	require.NoError(t, c.Close())

	settings := filepath.Join(t.TempDir(), "cli.yaml")
	require.NoError(t, os.WriteFile(settings, []byte("{}\n"), 0o600))
	read := func(format string, flags ...string) []byte {
		t.Helper()
		args := []string{"register", "read", "--addr", targetAddr(), "--config-file", settings, "--output", format}
		command := exec.CommandContext(ctx, bin, append(args, flags...)...)
		for _, env := range os.Environ() {
			if !strings.HasPrefix(env, "P4CTL_") {
				command.Env = append(command.Env, env)
			}
		}
		var stderr bytes.Buffer
		command.Stderr = &stderr
		out, err := command.Output()
		require.NoError(t, err, "%s", stderr.String())
		return out
	}
	require.Equal(t, "MyIngress.state[0]: 42\n", string(read("table", "--name", "state", "--index", "0")))
	for _, format := range []string{"json", "yaml"} {
		flags := []string{"--name", def.Name}
		if format == "yaml" {
			flags = append(flags, "--p4info", os.Getenv("P4RT_RESOURCE_P4INFO"), "--index", "-1")
		}
		out := read(format, flags...)
		var rows []map[string]any
		if format == "yaml" {
			require.NoError(t, yaml.Unmarshal(out, &rows))
		} else {
			require.NoError(t, json.Unmarshal(out, &rows))
		}
		require.Len(t, rows, 4)
		values := map[string]string{}
		for _, row := range rows {
			require.Equal(t, def.Name, row["name"])
			require.EqualValues(t, def.ID, row["id"])
			require.IsType(t, "", row["index"])
			require.IsType(t, "", row["value"])
			values[fmt.Sprint(row["index"])] = fmt.Sprint(row["value"])
		}
		require.Equal(t, map[string]string{"0": "42", "1": "0", "2": "256", "3": "511"}, values)
	}
}
