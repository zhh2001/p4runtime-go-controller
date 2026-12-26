package cmd

import (
	"strconv"
	"testing"

	p4configv1 "github.com/p4lang/p4runtime/go/p4/config/v1"
	p4v1 "github.com/p4lang/p4runtime/go/p4/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
)

func TestRegisterWrite(t *testing.T) {
	info := &p4configv1.P4Info{}
	require.NoError(t, prototext.Unmarshal([]byte(registerInfo), info))
	bits := func(b ...byte) *p4v1.P4Data {
		return &p4v1.P4Data{Data: &p4v1.P4Data_Bitstring{Bitstring: b}}
	}
	flags := &p4v1.P4Data{Data: &p4v1.P4Data_Tuple{Tuple: &p4v1.P4StructLike{
		Members: []*p4v1.P4Data{{Data: &p4v1.P4Data_Bool{Bool: false}}},
	}}}
	for _, tc := range []struct {
		name  string
		id    uint32
		index int64
		local bool
		value string
		want  *p4v1.P4Data
	}{
		{"state", 1, 0, false, "18446744073709551616", bits(1, 0, 0, 0, 0, 0, 0, 0, 0)},
		{"ingress.delta", 2, 3, true, "-0x100", bits(0xff, 0)},
		{"delta", 2, 1, false, "255", bits(0, 255)},
		{"flags", 3, 2, true, `{"tuple":{"members":[{"bool":false}]}}`, flags},
		{"ports", 4, 9007199254740993, true, "0X0000FF", bits(255)},
		{"labels", 5, 0, true, `{"bitstring":"AP8="}`, bits(0, 255)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, addr := startDialServer(t)
			mock.Mu.Lock()
			mock.GetPipelineResp = &p4v1.GetForwardingPipelineConfigResponse{Config: &p4v1.ForwardingPipelineConfig{P4Info: info}}
			mock.Mu.Unlock()
			settings := cliSettings(t, map[string]any{"addr": addr, "device-id": 7, "election-id": 3, "role": "tester", "output": "json"})
			args := []string{"--config-file", settings, "register", "write", "--name", tc.name, "--index", strconv.FormatInt(tc.index, 10), "--value", tc.value}
			if tc.local {
				args = append(args, "--p4info", registerFixture(t))
			}
			stdout, stderr, err := runCLIProcess(t, nil, args...)
			require.NoError(t, err, "%s", stderr)
			require.Empty(t, stdout)
			mock.Mu.Lock()
			defer mock.Mu.Unlock()
			if tc.local {
				require.Empty(t, mock.GetPipelineRequests)
			} else {
				require.Len(t, mock.GetPipelineRequests, 1)
			}
			require.Empty(t, mock.ReadRequests)
			require.Len(t, mock.WriteRequests, 1)
			req := mock.WriteRequests[0]
			require.EqualValues(t, 7, req.DeviceId)
			require.EqualValues(t, 3, req.ElectionId.GetLow())
			require.Equal(t, "tester", req.Role)
			require.Len(t, req.Updates, 1)
			require.Equal(t, p4v1.Update_MODIFY, req.Updates[0].Type)
			got := req.Updates[0].Entity.GetRegisterEntry()
			want := &p4v1.RegisterEntry{RegisterId: tc.id, Index: &p4v1.Index{Index: tc.index}, Data: tc.want}
			require.True(t, proto.Equal(want, got), "want %v, got %v", want, got)
		})
	}
}

func TestRegisterWriteInvalidInput(t *testing.T) {
	mock, addr := startDialServer(t)
	settings := cliSettings(t, map[string]any{"addr": addr})
	base := []string{"--config-file", settings, "register", "write", "--p4info", registerFixture(t)}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--index", "0", "--value", "1"}, "--name"},
		{[]string{"--name", "state", "--value", "1"}, "--index"},
		{[]string{"--name", "state", "--index", "0"}, "--value"},
		{[]string{"--name", "state", "--index", "0", "--value", ""}, "--value"},
		{[]string{"--name", "state", "--index", "-1", "--value", "1"}, "--index"},
		{[]string{"--name", "state", "--index", "4", "--value", "1"}, "outside array range"},
		{[]string{"--name", "state", "--index", "0", "--value", "-1"}, "unsigned"},
		{[]string{"--name", "missing", "--index", "0", "--value", "1"}, "not in pipeline"},
		{[]string{"--name", "delta", "--index", "0", "--value", "0x100"}, "exceeds"},
		{[]string{"--name", "flags", "--index", "0", "--value", "42"}, "P4Data JSON"},
		{[]string{"--name", "flags", "--index", "0", "--value", "{}"}, "missing P4Data"},
	} {
		stdout, stderr, err := runCLIProcess(t, nil, append(base, tc.args...)...)
		require.Error(t, err, "%v", tc.args)
		require.Empty(t, stdout)
		require.Contains(t, stderr, tc.want, "%v", tc.args)
	}
	mock.Mu.Lock()
	defer mock.Mu.Unlock()
	require.Zero(t, mock.ArbitrationEchoed)
	require.Empty(t, mock.WriteRequests)
}

func TestRegisterWriteErrors(t *testing.T) {
	mock, addr := startDialServer(t)
	settings := cliSettings(t, map[string]any{"addr": addr})
	base := []string{"--config-file", settings, "register", "write", "--p4info", registerFixture(t), "--index", "0"}
	mock.Mu.Lock()
	mock.OverrideWriteErr = status.Error(codes.PermissionDenied, "register is read-only")
	mock.Mu.Unlock()
	stdout, stderr, err := runCLIProcess(t, nil, append(base, "--name", "flags", "--value", `{"bool":false}`)...)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "tuple")
	stdout, stderr, err = runCLIProcess(t, nil, append(base, "--name", "state", "--value", "42")...)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "register is read-only")
	mock.Mu.Lock()
	defer mock.Mu.Unlock()
	require.Len(t, mock.WriteRequests, 1)
	require.EqualValues(t, 1, mock.WriteRequests[0].Updates[0].Entity.GetRegisterEntry().RegisterId)
}

func TestRegisterIntegerLiterals(t *testing.T) {
	signed := &registerInteger{width: 8, signed: true}
	for input, want := range map[string]string{"-0x1": "-1", "-128": "-128", "0X7f": "127", "010": "10", "0": "0"} {
		data, err := parseRegisterValue(signed, input)
		require.NoError(t, err)
		got, err := registerValue(signed, data)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	for _, input := range []string{"0xff", "-129", "128", "--1", "0x-1", "-0x+f", "1.5", "0x", "1_0", "0b1", " 42", "42 "} {
		_, err := parseRegisterValue(signed, input)
		require.Error(t, err, "%q", input)
	}
}
