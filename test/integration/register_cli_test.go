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
	"github.com/zhh2001/p4runtime-go-controller/v2/pipeline"
	"github.com/zhh2001/p4runtime-go-controller/v2/register"
)

func setupRegisterCLI(t *testing.T, ctx context.Context) (*pipeline.Pipeline, func(...string) *exec.Cmd) {
	t.Helper()
	bin := os.Getenv("P4RT_CLI_BIN")
	if bin == "" {
		t.Skip("P4RT_CLI_BIN unset")
	}
	p := resourcePipeline(t)
	c, err := client.Dial(ctx, targetAddr(), client.WithDeviceID(1), client.WithElectionID(client.ElectionID{Low: 1}), client.WithInsecure())
	require.NoError(t, err)
	// Release the primary session before the CLI arbitrates.
	defer c.Close()
	_, err = c.SetPipeline(ctx, p, client.SetPipelineOptions{})
	require.NoError(t, err)
	r, err := register.NewReader(c, p)
	require.NoError(t, err)
	for i, value := range [][]byte{{42}, {0}, {1, 0}, {1, 255}} {
		require.NoError(t, r.Write(ctx, "state", int64(i), value))
	}
	settings := filepath.Join(t.TempDir(), "cli.yaml")
	require.NoError(t, os.WriteFile(settings, []byte("{}\n"), 0o600))
	return p, func(args ...string) *exec.Cmd {
		base := []string{"--addr", targetAddr(), "--config-file", settings, "register"}
		command := exec.CommandContext(ctx, bin, append(base, args...)...)
		for _, env := range os.Environ() {
			if !strings.HasPrefix(env, "P4CTL_") {
				command.Env = append(command.Env, env)
			}
		}
		return command
	}
}

func TestBMv2_RegisterCLIRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	p, cli := setupRegisterCLI(t, ctx)
	def, ok := p.Register("state")
	require.True(t, ok)
	read := func(format string, flags ...string) []byte {
		t.Helper()
		command := cli(append([]string{"read", "--output", format}, flags...)...)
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

func TestBMv2_RegisterCLIWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	p, cli := setupRegisterCLI(t, ctx)
	checkCells := func(want map[int64][]byte) {
		t.Helper()
		c, err := client.Dial(ctx, targetAddr(), client.WithDeviceID(1), client.WithElectionID(client.ElectionID{Low: 1}), client.WithInsecure())
		require.NoError(t, err)
		defer c.Close()
		r, err := register.NewReader(c, p)
		require.NoError(t, err)
		entries, err := r.Read(ctx, "state", -1)
		require.NoError(t, err)
		require.Len(t, entries, len(want))
		got := make(map[int64][]byte, len(entries))
		for _, entry := range entries {
			require.NotNil(t, entry.Index)
			got[entry.Index.Index] = entry.GetData().GetBitstring()
		}
		require.Equal(t, want, got)
	}

	want := map[int64][]byte{0: {42}, 1: {0}, 2: {1, 0}, 3: {1, 255}}
	for _, tc := range []struct {
		name    string
		index   int64
		value   string
		local   bool
		encoded []byte
		errText string
	}{
		{"state", 0, "511", false, []byte{1, 255}, ""},
		{"MyIngress.state", 3, "0x00", true, []byte{0}, ""},
		{"state", 0, "512", false, nil, "exceeds"},
		{"state", -1, "1", false, nil, "--index"},
		{"state", 4, "1", true, nil, "outside array range"},
	} {
		args := []string{"write", "--name", tc.name, "--index", fmt.Sprint(tc.index), "--value", tc.value}
		if tc.local {
			args = append(args, "--p4info", os.Getenv("P4RT_RESOURCE_P4INFO"))
		}
		command := cli(args...)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		out, err := command.Output()
		require.Empty(t, out)
		if tc.errText != "" {
			require.Error(t, err)
			require.Contains(t, stderr.String(), tc.errText)
		} else {
			require.NoError(t, err, "%s", stderr.String())
			want[tc.index] = tc.encoded
		}
		checkCells(want)
	}
}
