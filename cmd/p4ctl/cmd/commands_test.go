package cmd

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	p4configv1 "github.com/p4lang/p4runtime/go/p4/config/v1"
	p4v1 "github.com/p4lang/p4runtime/go/p4/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
)

const l2InfoPath = "../../../examples/testdata/l2.p4info.txt"

func TestCLI_ConnectText(t *testing.T) {
	mock, addr := startDialServer(t)
	settings := cliSettings(t, map[string]any{"addr": addr, "device-id": 7, "election-id": 42})
	stdout, stderr, err := runCLIProcess(t, nil, "--config-file", settings, "connect")
	require.NoError(t, err, "%s", stderr)
	require.Equal(t, "connected: device_id=7 election_id=0:42 state=primary primary=true\n", stdout)
	mock.Mu.Lock()
	defer mock.Mu.Unlock()
	require.EqualValues(t, 7, mock.LastArbitrationUpdate.GetDeviceId())
	require.EqualValues(t, 42, mock.LastArbitrationUpdate.GetElectionId().GetLow())
}

func TestCLI_PipelineText(t *testing.T) {
	raw, err := os.ReadFile(l2InfoPath)
	require.NoError(t, err)
	info := &p4configv1.P4Info{}
	require.NoError(t, prototext.Unmarshal(raw, info))
	mock, addr := startDialServer(t)
	mock.Mu.Lock()
	mock.SetPipelineErrByAction = map[p4v1.SetForwardingPipelineConfigRequest_Action]error{
		p4v1.SetForwardingPipelineConfigRequest_VERIFY_AND_COMMIT: status.Error(codes.Unimplemented, "unsupported action"),
	}
	mock.GetPipelineResp = &p4v1.GetForwardingPipelineConfigResponse{Config: &p4v1.ForwardingPipelineConfig{P4Info: info}}
	mock.Mu.Unlock()
	settings := cliSettings(t, map[string]any{"addr": addr})
	stdout, stderr, err := runCLIProcess(t, nil, "--config-file", settings, "pipeline", "set", "--p4info", l2InfoPath)
	require.NoError(t, err, "%s", stderr)
	require.Equal(t, "pipeline installed via RECONCILE_AND_COMMIT (attempted [VERIFY_AND_COMMIT RECONCILE_AND_COMMIT])\n", stdout)

	stdout, stderr, err = runCLIProcess(t, nil, "--config-file", settings, "pipeline", "get")
	require.NoError(t, err, "%s", stderr)
	require.Equal(t, "tables=1 actions=3 counters=1 meters=0 registers=0 digests=0\n", stdout)
}

func TestCLI_TableReadText(t *testing.T) {
	mock, addr := startDialServer(t)
	entry := &p4v1.TableEntry{
		TableId: 0x02000001,
		Match: []*p4v1.FieldMatch{{FieldId: 1, FieldMatchType: &p4v1.FieldMatch_Exact_{
			Exact: &p4v1.FieldMatch_Exact{Value: []byte{0, 1, 2, 3, 4, 5}},
		}}},
		Action: &p4v1.TableAction{Type: &p4v1.TableAction_Action{Action: &p4v1.Action{ActionId: 0x01000004}}},
	}
	mock.Mu.Lock()
	mock.OverrideReadResp = []*p4v1.ReadResponse{{Entities: []*p4v1.Entity{{Entity: &p4v1.Entity_TableEntry{TableEntry: entry}}}}}
	mock.Mu.Unlock()
	settings := cliSettings(t, map[string]any{"addr": addr})
	stdout, stderr, err := runCLIProcess(t, nil, "--config-file", settings, "table", "read", "--p4info", l2InfoPath, "--table", "t_l2")
	require.NoError(t, err, "%s", stderr)
	require.Equal(t, "MyIngress.t_l2 id=33554433 priority=0 match=1 action=action_id:16777220\n", stdout)
	mock.Mu.Lock()
	defer mock.Mu.Unlock()
	require.Len(t, mock.ReadRequests, 1)
	require.Len(t, mock.ReadRequests[0].Entities, 1)
	require.Equal(t, entry.TableId, mock.ReadRequests[0].Entities[0].GetTableEntry().GetTableId())
}

func TestCLI_CounterReadText(t *testing.T) {
	response := func(index, packets, bytes int64) *p4v1.ReadResponse {
		entry := &p4v1.CounterEntry{
			CounterId: 0x12000001,
			Index:     &p4v1.Index{Index: index},
			Data:      &p4v1.CounterData{PacketCount: packets, ByteCount: bytes},
		}
		return &p4v1.ReadResponse{Entities: []*p4v1.Entity{{Entity: &p4v1.Entity_CounterEntry{CounterEntry: entry}}}}
	}
	for _, tc := range []struct {
		name      string
		args      []string
		wantIndex *p4v1.Index
		responses []*p4v1.ReadResponse
		want      string
	}{
		{"index zero", []string{"--index", "0"}, &p4v1.Index{Index: 0}, []*p4v1.ReadResponse{response(0, 0, 0)},
			"MyIngress.pkt_counter[0]: packets=0 bytes=0\n"},
		{"all indexes", nil, nil, []*p4v1.ReadResponse{response(0, 1, 64), response(511, math.MaxInt64, math.MinInt64)},
			"MyIngress.pkt_counter[0]: packets=1 bytes=64\nMyIngress.pkt_counter[511]: packets=9223372036854775807 bytes=-9223372036854775808\n"},
		{"empty", []string{"--index", "-1"}, nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, addr := startDialServer(t)
			mock.Mu.Lock()
			mock.OverrideReadResp = tc.responses
			mock.Mu.Unlock()
			settings := cliSettings(t, map[string]any{"addr": addr})
			args := []string{"--config-file", settings, "counter", "read", "--p4info", l2InfoPath, "--counter", "pkt_counter"}
			stdout, stderr, err := runCLIProcess(t, nil, append(args, tc.args...)...)
			require.NoError(t, err, "%s", stderr)
			require.Equal(t, tc.want, stdout)
			mock.Mu.Lock()
			defer mock.Mu.Unlock()
			require.Len(t, mock.ReadRequests, 1)
			require.Len(t, mock.ReadRequests[0].Entities, 1)
			entry := mock.ReadRequests[0].Entities[0].GetCounterEntry()
			want := &p4v1.CounterEntry{CounterId: 0x12000001, Index: tc.wantIndex}
			require.True(t, proto.Equal(want, entry), "unexpected counter selector: %v", entry)
		})
	}
}

func requireCLIError(t *testing.T, settings, want string, args ...string) {
	t.Helper()
	stdout, stderr, err := runCLIProcess(t, nil, append([]string{"--config-file", settings}, args...)...)
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, stderr, want)
}

func TestCLI_CommandInputErrors(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.txt")
	invalid := filepath.Join(dir, "invalid.txt")
	require.NoError(t, os.WriteFile(invalid, []byte("tables {"), 0o600))
	mock, addr := startDialServer(t)
	settings := cliSettings(t, map[string]any{"addr": addr})
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"pipeline missing flag", []string{"pipeline", "set"}, "--p4info is required"},
		{"pipeline missing file", []string{"pipeline", "set", "--p4info", missing}, "read p4info"},
		{"pipeline missing config", []string{"pipeline", "set", "--p4info", l2InfoPath, "--config", missing}, "read config"},
		{"pipeline malformed file", []string{"pipeline", "set", "--p4info", invalid}, "parse p4info"},
		{"table missing name", []string{"table", "read", "--p4info", l2InfoPath}, "--table and --p4info required"},
		{"table missing file", []string{"table", "read", "--p4info", missing, "--table", "t_l2"}, "read p4info"},
		{"table unknown name", []string{"table", "read", "--p4info", l2InfoPath, "--table", "other"}, `table "other" not in pipeline`},
		{"delete missing flag", []string{"table", "delete", "--table", "t_l2"}, "--table and --p4info required"},
		{"delete malformed file", []string{"table", "delete", "--p4info", invalid, "--table", "t_l2"}, "unmarshal P4Info"},
		{"insert missing action", []string{"table", "insert", "--p4info", l2InfoPath, "--table", "t_l2"}, "--action required for INSERT"},
		{"modify unknown action", []string{"table", "modify", "--p4info", l2InfoPath, "--table", "t_l2", "--action", "other", "--param", "port=1"}, `action "other" not in pipeline`},
		{"counter missing name", []string{"counter", "read", "--p4info", l2InfoPath}, "--p4info and --counter required"},
		{"counter missing flag", []string{"counter", "read", "--counter", "pkt_counter"}, "--p4info and --counter required"},
		{"counter missing file", []string{"counter", "read", "--p4info", missing, "--counter", "pkt_counter"}, "missing.txt"},
		{"counter malformed file", []string{"counter", "read", "--p4info", invalid, "--counter", "pkt_counter"}, "unmarshal P4Info"},
		{"register missing file", []string{"register", "read", "--p4info", missing, "--name", "state"}, "read p4info"},
		{"register malformed file", []string{"register", "write", "--p4info", invalid, "--name", "state", "--index", "0", "--value", "1"}, "unmarshal P4Info"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireCLIError(t, settings, tc.want, tc.args...)
		})
	}
	mock.Mu.Lock()
	defer mock.Mu.Unlock()
	require.Zero(t, mock.ArbitrationEchoed, "invalid input should be rejected before connecting")
}

func TestCLI_CommandDialErrors(t *testing.T) {
	settings := cliSettings(t, map[string]any{"insecure": true, "tls-ca": "ca.pem"})
	requireCLIError(t, settings, "TLS options require --insecure=false", "connect")
	for _, args := range [][]string{
		{"pipeline", "set", "--p4info", l2InfoPath},
		{"pipeline", "get"},
		{"table", "read", "--p4info", l2InfoPath, "--table", "t_l2"},
		{"table", "delete", "--p4info", l2InfoPath, "--table", "t_l2", "--match", "hdr.eth.dst=1"},
		{"counter", "read", "--p4info", l2InfoPath, "--counter", "pkt_counter"},
		{"register", "read", "--name", "state"},
	} {
		t.Run(args[0]+" "+args[1], func(t *testing.T) {
			requireCLIError(t, settings, "TLS options require --insecure=false", args...)
		})
	}
}

func TestCLI_CounterReadInvalidSelector(t *testing.T) {
	mock, addr := startDialServer(t)
	settings := cliSettings(t, map[string]any{"addr": addr})
	requireCLIError(t, settings, `counter "other" not in pipeline`, "counter", "read", "--p4info", l2InfoPath, "--counter", "other")
	requireCLIError(t, settings, "index must be -1 or non-negative", "counter", "read", "--p4info", l2InfoPath, "--counter", "pkt_counter", "--index", "-2")
	requireCLIError(t, settings, "index 512 outside array range", "counter", "read", "--p4info", l2InfoPath, "--counter", "pkt_counter", "--index", "512")
	mock.Mu.Lock()
	defer mock.Mu.Unlock()
	require.Empty(t, mock.ReadRequests)
}

func TestCLI_CommandTargetErrors(t *testing.T) {
	// A Read may fail after the target has already streamed a row.
	mock, addr := startDialServer(t, grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		err := handler(srv, stream)
		if err == nil && info.FullMethod == p4v1.P4Runtime_Read_FullMethodName {
			return status.Error(codes.Aborted, "read aborted")
		}
		return err
	}))
	mock.Mu.Lock()
	mock.OverrideReadResp = []*p4v1.ReadResponse{{Entities: []*p4v1.Entity{
		{Entity: &p4v1.Entity_TableEntry{TableEntry: &p4v1.TableEntry{TableId: 0x02000001}}},
		{Entity: &p4v1.Entity_CounterEntry{CounterEntry: &p4v1.CounterEntry{CounterId: 0x12000001}}},
	}}}
	mock.SetPipelineErrByAction = map[p4v1.SetForwardingPipelineConfigRequest_Action]error{
		p4v1.SetForwardingPipelineConfigRequest_VERIFY_AND_COMMIT: status.Error(codes.InvalidArgument, "config rejected"),
	}
	mock.OverrideGetPipelineErr = status.Error(codes.FailedPrecondition, "no active pipeline")
	mock.Mu.Unlock()
	settings := cliSettings(t, map[string]any{"addr": addr})
	requireCLIError(t, settings, "config rejected", "pipeline", "set", "--p4info", l2InfoPath)
	requireCLIError(t, settings, "no active pipeline", "pipeline", "get")
	requireCLIError(t, settings, "read aborted", "table", "read", "--p4info", l2InfoPath, "--table", "t_l2")
	requireCLIError(t, settings, "read aborted", "counter", "read", "--p4info", l2InfoPath, "--counter", "pkt_counter")
	requireCLIError(t, settings, "read aborted", "register", "read", "--p4info", registerFixture(t), "--name", "state")
}
