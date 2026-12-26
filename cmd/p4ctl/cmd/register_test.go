package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	p4configv1 "github.com/p4lang/p4runtime/go/p4/config/v1"
	p4v1 "github.com/p4lang/p4runtime/go/p4/v1"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/prototext"
)

const registerInfo = `
registers {
  preamble { id: 1 name: "ingress.state" alias: "state" }
  type_spec { bitstring { bit { bitwidth: 65 } } }
  size: 4
}
registers {
  preamble { id: 2 name: "ingress.delta" alias: "delta" }
  type_spec { new_type { name: "Delta" } }
  size: 4
}
registers {
  preamble { id: 3 name: "ingress.flags" alias: "flags" }
  type_spec { tuple { members { bool {} } } }
  size: 4
}
registers {
  preamble { id: 4 name: "ingress.ports" alias: "ports" }
  type_spec { new_type { name: "Port" } }
  index_type_name { name: "Port" }
  size: 4
}
registers {
  preamble { id: 5 name: "ingress.labels" alias: "labels" }
  type_spec { new_type { name: "Label" } }
  size: 4
}
type_info {
  new_types { key: "Delta" value { original_type { bitstring { int { bitwidth: 9 } } } } }
  new_types { key: "Port" value { translated_type { sdn_bitwidth: 64 } } }
  new_types { key: "Label" value { translated_type { sdn_string {} } } }
}
`

func registerFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "registers.txtpb")
	require.NoError(t, os.WriteFile(path, []byte(registerInfo), 0o600))
	return path
}

func registerResponse(id uint32, index int64, data *p4v1.P4Data) *p4v1.ReadResponse {
	return &p4v1.ReadResponse{Entities: []*p4v1.Entity{{
		Entity: &p4v1.Entity_RegisterEntry{RegisterEntry: &p4v1.RegisterEntry{
			RegisterId: id, Index: &p4v1.Index{Index: index}, Data: data,
		}},
	}}}
}

func TestRegisterRead(t *testing.T) {
	info := &p4configv1.P4Info{}
	require.NoError(t, prototext.Unmarshal([]byte(registerInfo), info))
	bits := func(value ...byte) *p4v1.P4Data {
		return &p4v1.P4Data{Data: &p4v1.P4Data_Bitstring{Bitstring: value}}
	}
	flags := &p4v1.P4Data{Data: &p4v1.P4Data_Tuple{Tuple: &p4v1.P4StructLike{
		Members: []*p4v1.P4Data{{Data: &p4v1.P4Data_Bool{Bool: false}}},
	}}}
	for _, tc := range []struct {
		name, format string
		id           uint32
		local        bool
		index        string
		responses    []*p4v1.ReadResponse
		want         string
	}{
		{"state", "json", 1, false, "0",
			[]*p4v1.ReadResponse{registerResponse(1, 0, bits(1, 0, 0, 0, 0, 0, 0, 0, 0))},
			`[{"name":"ingress.state","id":1,"index":"0","value":"18446744073709551616"}]`},
		{"ingress.delta", "table", 2, true, "",
			[]*p4v1.ReadResponse{registerResponse(2, 0, bits(0xff, 0x00)), registerResponse(2, 1, bits(0x00, 0xff))},
			"ingress.delta[0]: -256\ningress.delta[1]: 255\n"},
		{"flags", "yaml", 3, false, "-1",
			[]*p4v1.ReadResponse{registerResponse(3, 2, flags)},
			`[{"name":"ingress.flags","id":3,"index":"2","value":{"tuple":{"members":[{"bool":false}]}}}]`},
		{"state", "yaml", 1, false, "", nil, "[]"},
		{"labels", "json", 5, false, "0",
			[]*p4v1.ReadResponse{registerResponse(5, 0, bits(0, 255))},
			`[{"name":"ingress.labels","id":5,"index":"0","value":{"bitstring":"AP8="}}]`},
		{"ports", "json", 4, true, "9007199254740993",
			[]*p4v1.ReadResponse{registerResponse(4, 9007199254740993, bits(255))},
			`[{"name":"ingress.ports","id":4,"index":"9007199254740993","value":"255"}]`},
	} {
		t.Run(tc.name+"/"+tc.format, func(t *testing.T) {
			mock, addr := startDialServer(t)
			mock.Mu.Lock()
			mock.GetPipelineResp = &p4v1.GetForwardingPipelineConfigResponse{Config: &p4v1.ForwardingPipelineConfig{P4Info: info}}
			mock.OverrideReadResp = tc.responses
			mock.Mu.Unlock()
			settings := cliSettings(t, map[string]any{"addr": addr, "output": tc.format, "role": "tester"})
			args := []string{"--config-file", settings, "register", "read", "--name", tc.name}
			if tc.local {
				args = append(args, "--p4info", registerFixture(t))
			}
			if tc.index != "" {
				args = append(args, "--index", tc.index)
			}
			stdout, stderr, err := runCLIProcess(t, nil, args...)
			require.NoError(t, err, "%s", stderr)
			if tc.format == "table" {
				require.Equal(t, tc.want, stdout)
			} else {
				require.JSONEq(t, tc.want, string(outputJSON(t, tc.format, stdout)))
			}
			mock.Mu.Lock()
			defer mock.Mu.Unlock()
			if tc.local {
				require.Empty(t, mock.GetPipelineRequests)
			} else {
				require.Len(t, mock.GetPipelineRequests, 1)
			}
			require.Empty(t, mock.WriteRequests)
			require.Len(t, mock.ReadRequests, 1)
			req := mock.ReadRequests[0]
			require.Equal(t, "tester", req.Role)
			require.Len(t, req.Entities, 1)
			entry := req.Entities[0].GetRegisterEntry()
			require.Equal(t, tc.id, entry.GetRegisterId())
			if tc.index != "" && tc.index != "-1" {
				require.NotNil(t, entry.Index)
				require.Equal(t, tc.index, strconv.FormatInt(entry.Index.Index, 10))
			} else {
				require.Nil(t, entry.Index)
			}
		})
	}
}

func TestRegisterReadInvalidInput(t *testing.T) {
	mock, addr := startDialServer(t)
	settings := cliSettings(t, map[string]any{"addr": addr})
	path := registerFixture(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "--name"},
		{[]string{"--name", "state", "--index", "-2"}, "--index"},
		{[]string{"--name", "state", "--p4info", ""}, "--p4info"},
		{[]string{"--name", "missing", "--p4info", path}, "not in pipeline"},
		{[]string{"--name", "state", "--p4info", path, "--index", "4"}, "outside array range"},
	} {
		args := append([]string{"--config-file", settings, "register", "read"}, tc.args...)
		stdout, stderr, err := runCLIProcess(t, nil, args...)
		require.Error(t, err)
		require.Empty(t, stdout)
		require.Contains(t, stderr, tc.want)
	}
	mock.Mu.Lock()
	defer mock.Mu.Unlock()
	require.Zero(t, mock.ArbitrationEchoed)
}

func TestRegisterReadErrors(t *testing.T) {
	mock, addr := startDialServer(t)
	settings := cliSettings(t, map[string]any{"addr": addr})
	args := []string{"--config-file", settings, "register", "read", "--name", "delta"}
	stdout, stderr, err := runCLIProcess(t, nil, args...)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "get P4Info from target")

	valid := registerResponse(2, 0, &p4v1.P4Data{Data: &p4v1.P4Data_Bitstring{Bitstring: []byte{1}}})
	overflow := registerResponse(2, 1, &p4v1.P4Data{Data: &p4v1.P4Data_Bitstring{Bitstring: []byte{1, 0}}})
	mock.Mu.Lock()
	mock.OverrideReadResp = []*p4v1.ReadResponse{valid, overflow}
	mock.Mu.Unlock()
	stdout, stderr, err = runCLIProcess(t, nil, append(args, "--p4info", registerFixture(t))...)
	require.Error(t, err)
	require.Empty(t, stdout, "a malformed row must not leave a partial table")
	require.Contains(t, stderr, "ingress.delta[1]")
	require.Contains(t, stderr, "exceeds 9-bit width")
}

func TestRegisterInvalidNamedTypes(t *testing.T) {
	const definitions = `
registers {
  preamble { id: 1 name: "unknown" }
  type_spec { new_type { name: "Missing" } }
  size: 1
}
registers {
  preamble { id: 2 name: "recursive" }
  type_spec { new_type { name: "Loop" } }
  size: 1
}
type_info {
  new_types { key: "Loop" value { original_type { new_type { name: "Loop" } } } }
}`
	info := &p4configv1.P4Info{}
	require.NoError(t, prototext.Unmarshal([]byte(definitions), info))
	mock, addr := startDialServer(t)
	mock.Mu.Lock()
	mock.GetPipelineResp = &p4v1.GetForwardingPipelineConfigResponse{Config: &p4v1.ForwardingPipelineConfig{P4Info: info}}
	mock.Mu.Unlock()
	settings := cliSettings(t, map[string]any{"addr": addr})
	requireCLIError(t, settings, `unknown or recursive register type "Missing"`, "register", "write", "--name", "unknown", "--index", "0", "--value", "1")
	requireCLIError(t, settings, `unknown or recursive register type "Loop"`, "register", "read", "--name", "recursive")
	mock.Mu.Lock()
	defer mock.Mu.Unlock()
	require.Empty(t, mock.WriteRequests)
}

func TestPrintRegisterInvalidResponse(t *testing.T) {
	p, err := readPipeline(registerFixture(t))
	require.NoError(t, err)
	def, ok := p.Register("delta")
	require.True(t, ok)
	setDialFlags(t, globalFlags{Output: "table"})
	bits := &p4v1.P4Data{Data: &p4v1.P4Data_Bitstring{Bitstring: []byte{1}}}
	valid := &p4v1.RegisterEntry{RegisterId: 2, Index: &p4v1.Index{Index: 0}, Data: bits}
	next := &p4v1.Index{Index: 1}
	for _, tc := range []struct {
		name  string
		index int64
		entry *p4v1.RegisterEntry
		want  string
	}{
		{"wrong register", -1, &p4v1.RegisterEntry{RegisterId: 1, Index: next, Data: bits}, "got id 1"},
		{"missing index", -1, &p4v1.RegisterEntry{RegisterId: 2, Data: bits}, "with an index"},
		{"negative index", -1, &p4v1.RegisterEntry{RegisterId: 2, Index: &p4v1.Index{Index: -1}, Data: bits}, "index must be non-negative"},
		{"out of range", -1, &p4v1.RegisterEntry{RegisterId: 2, Index: &p4v1.Index{Index: 4}, Data: bits}, "index 4 outside array range"},
		{"wrong cell", 0, &p4v1.RegisterEntry{RegisterId: 2, Index: next, Data: bits}, "expected ingress.delta[0], got index 1"},
		{"missing data", -1, &p4v1.RegisterEntry{RegisterId: 2, Index: next}, "ingress.delta[1]: missing register value"},
		{"empty bitstring", -1, &p4v1.RegisterEntry{RegisterId: 2, Index: next, Data: &p4v1.P4Data{Data: &p4v1.P4Data_Bitstring{}}}, "expected a nonempty P4Data.bitstring"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			err := printRegister(cmd, p, def, tc.index, []*p4v1.RegisterEntry{valid, tc.entry})
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out.String(), "a bad row must not leave a partial table")
		})
	}
}

func TestPrintRegisterWriteError(t *testing.T) {
	p, err := readPipeline(registerFixture(t))
	require.NoError(t, err)
	def, ok := p.Register("delta")
	require.True(t, ok)
	setDialFlags(t, globalFlags{Output: "table"})
	writeErr := errors.New("output unavailable")
	cmd := &cobra.Command{}
	cmd.SetOut(outputErrorWriter{writeErr})
	entry := &p4v1.RegisterEntry{RegisterId: def.ID, Index: &p4v1.Index{}, Data: &p4v1.P4Data{Data: &p4v1.P4Data_Bitstring{Bitstring: []byte{1}}}}
	require.ErrorIs(t, printRegister(cmd, p, def, 0, []*p4v1.RegisterEntry{entry}), writeErr)
}
