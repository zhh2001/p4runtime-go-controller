package cmd

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	p4configv1 "github.com/p4lang/p4runtime/go/p4/config/v1"
	p4v1 "github.com/p4lang/p4runtime/go/p4/v1"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"

	errs "github.com/zhh2001/p4runtime-go-controller/v2/errors"
)

const packetInfoPath = "../../../examples/testdata/l2.p4info.txt"

type packetCommandServer struct {
	p4v1.UnimplementedP4RuntimeServer
	packet chan *p4v1.PacketOut
	half   chan struct{}
	final  chan error
	ended  chan struct{}
}

func writePacketInfo(t *testing.T, info *p4configv1.P4Info) string {
	t.Helper()
	data, err := prototext.Marshal(info)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "packet.p4info.txt")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func setPacketInput(t *testing.T, info string, port uint64, payload string) {
	t.Helper()
	oldInfo, oldPort, oldHex := packetP4Info, packetPort, packetHex
	t.Cleanup(func() { packetP4Info, packetPort, packetHex = oldInfo, oldPort, oldHex })
	packetP4Info, packetPort, packetHex = info, port, payload
}

func TestPacketCommandErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.txt")
	invalid := filepath.Join(t.TempDir(), "invalid.txt")
	require.NoError(t, os.WriteFile(invalid, []byte("tables {"), 0o600))
	// Invalid TLS flags make any attempt to dial fail before opening a connection.
	setDialFlags(t, globalFlags{Insecure: true, TLSCA: "ca.pem"})
	for _, tc := range []struct {
		name    string
		cmd     *cobra.Command
		info    string
		payload string
		want    string
		cause   error
	}{
		{"send without p4info", packetSendCmd, "", "ab", "--p4info and --hex required", nil},
		{"send without hex", packetSendCmd, packetInfoPath, "", "--p4info and --hex required", nil},
		{"send odd hex", packetSendCmd, packetInfoPath, "abc", "parse hex", hex.ErrLength},
		{"send invalid hex", packetSendCmd, packetInfoPath, "zz", "parse hex", hex.InvalidByteError('z')},
		{"send missing file", packetSendCmd, missing, "ab", "missing.txt", os.ErrNotExist},
		{"send malformed p4info", packetSendCmd, invalid, "ab", "unmarshal P4Info", nil},
		{"send dial error", packetSendCmd, packetInfoPath, "ab", "TLS options require --insecure=false", nil},
		{"sniff without p4info", packetSniffCmd, "", "", "--p4info required", nil},
		{"sniff missing file", packetSniffCmd, missing, "", "missing.txt", os.ErrNotExist},
		{"sniff malformed p4info", packetSniffCmd, invalid, "", "unmarshal P4Info", nil},
		{"sniff dial error", packetSniffCmd, packetInfoPath, "", "TLS options require --insecure=false", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setPacketInput(t, tc.info, 1, tc.payload)
			command := &cobra.Command{}
			command.SetContext(t.Context())
			err := tc.cmd.RunE(command, nil)
			require.ErrorContains(t, err, tc.want)
			if tc.cause != nil {
				require.ErrorIs(t, err, tc.cause)
			}
		})
	}
}

func TestPacketSendMissingMetadata(t *testing.T) {
	info := &p4configv1.P4Info{ControllerPacketMetadata: []*p4configv1.ControllerPacketMetadata{{
		Preamble: &p4configv1.Preamble{Id: 2, Name: "packet_out"},
		Metadata: []*p4configv1.ControllerPacketMetadata_Metadata{
			{Id: 1, Name: "egress_port", Bitwidth: 9},
			{Id: 2, Name: "queue_id", Bitwidth: 3},
		},
	}}}
	setPacketInput(t, writePacketInfo(t, info), 1, "dead")
	mock, addr := startDialServer(t)
	setDialFlags(t, globalFlags{Addr: addr, DeviceID: 1, Election: 1, Insecure: true})
	command := &cobra.Command{}
	command.SetContext(t.Context())
	require.ErrorContains(t, packetSendCmd.RunE(command, nil), `missing metadata "queue_id"`)
	mock.Mu.Lock()
	defer mock.Mu.Unlock()
	require.Empty(t, mock.ReceivedPacketOuts)
}

func TestPacketSendMetadata(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bits    int32
		port    uint64
		padding bool
		want    []byte
	}{
		{name: "zero", bits: 9, padding: true, want: []byte{0}},
		{name: "9-bit maximum", bits: 9, port: 511, padding: true, want: []byte{1, 255}},
		{name: "16-bit port", bits: 16, port: 65535, padding: true, want: []byte{255, 255}},
		{name: "without padding", bits: 8, port: 255, want: []byte{255}},
		{name: "64-bit maximum", bits: 64, port: ^uint64(0), want: []byte{255, 255, 255, 255, 255, 255, 255, 255}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := []*p4configv1.ControllerPacketMetadata_Metadata{}
			want := &p4v1.PacketOut{Payload: []byte{0xde, 0xad}}
			if tc.padding {
				fields = append(fields, &p4configv1.ControllerPacketMetadata_Metadata{Id: 7, Name: "_pad", Bitwidth: 7})
				want.Metadata = append(want.Metadata, &p4v1.PacketMetadata{MetadataId: 7, Value: []byte{0}})
			}
			fields = append(fields, &p4configv1.ControllerPacketMetadata_Metadata{Id: 4, Name: "egress_port", Bitwidth: tc.bits})
			want.Metadata = append(want.Metadata, &p4v1.PacketMetadata{MetadataId: 4, Value: tc.want})
			info := &p4configv1.P4Info{ControllerPacketMetadata: []*p4configv1.ControllerPacketMetadata{{Preamble: &p4configv1.Preamble{Id: 2, Name: "packet_out"}, Metadata: fields}}}
			setPacketInput(t, writePacketInfo(t, info), tc.port, "dead")
			mock := &packetCommandServer{packet: make(chan *p4v1.PacketOut, 1), half: make(chan struct{}), final: make(chan error, 1), ended: make(chan struct{})}
			mock.final <- nil
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server := grpc.NewServer()
			p4v1.RegisterP4RuntimeServer(server, mock)
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			setDialFlags(t, globalFlags{Addr: listener.Addr().String(), DeviceID: 1, Election: 1, Insecure: true})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			command := &cobra.Command{}
			command.SetContext(ctx)
			require.NoError(t, packetSendCmd.RunE(command, nil))
			require.True(t, proto.Equal(want, <-mock.packet))
		})
	}
}

func TestPacketSendMetadataErrorsBeforeDial(t *testing.T) {
	for _, tc := range []struct {
		name  string
		info  *p4configv1.P4Info
		port  uint64
		want  string
		width bool
	}{
		{name: "no header", info: &p4configv1.P4Info{}, want: "packet_out"},
		{name: "no egress port", info: &p4configv1.P4Info{ControllerPacketMetadata: []*p4configv1.ControllerPacketMetadata{{Preamble: &p4configv1.Preamble{Id: 2, Name: "packet_out"}}}}, want: "egress_port"},
		{name: "overflow", info: &p4configv1.P4Info{ControllerPacketMetadata: []*p4configv1.ControllerPacketMetadata{{Preamble: &p4configv1.Preamble{Id: 2, Name: "packet_out"}, Metadata: []*p4configv1.ControllerPacketMetadata_Metadata{{Id: 1, Name: "egress_port", Bitwidth: 9}}}}}, port: 512, want: "--port", width: true},
		{name: "invalid width", info: &p4configv1.P4Info{ControllerPacketMetadata: []*p4configv1.ControllerPacketMetadata{{Preamble: &p4configv1.Preamble{Id: 2, Name: "packet_out"}, Metadata: []*p4configv1.ControllerPacketMetadata_Metadata{{Id: 1, Name: "egress_port"}}}}}, want: "bitwidth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setPacketInput(t, writePacketInfo(t, tc.info), tc.port, "dead")
			setDialFlags(t, globalFlags{Addr: "127.0.0.1:0", DeviceID: 1, Election: 1, Insecure: true})
			command := &cobra.Command{}
			command.SetContext(context.Background())
			var err error
			require.NotPanics(t, func() { err = packetSendCmd.RunE(command, nil) })
			require.ErrorContains(t, err, tc.want)
			if tc.width {
				require.ErrorIs(t, err, errs.ErrInvalidBitWidth)
			}
		})
	}
}

func (s *packetCommandServer) StreamChannel(stream p4v1.P4Runtime_StreamChannelServer) error {
	defer close(s.ended)
	arb, err := stream.Recv()
	if err != nil {
		return err
	}
	response := arb.GetArbitration()
	response.Status = &rpcstatus.Status{Code: int32(codes.OK)}
	if err := stream.Send(&p4v1.StreamMessageResponse{Update: &p4v1.StreamMessageResponse_Arbitration{Arbitration: response}}); err != nil {
		return err
	}
	packet, err := stream.Recv()
	if err != nil {
		return err
	}
	s.packet <- packet.GetPacket()
	if _, err = stream.Recv(); !errors.Is(err, io.EOF) {
		return err
	}
	close(s.half)
	select {
	case err := <-s.final:
		return err
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
}

func TestPacketSendWaitsForFinalStatus(t *testing.T) {
	for _, mode := range []string{"success", "target error", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			mock := &packetCommandServer{packet: make(chan *p4v1.PacketOut, 1), half: make(chan struct{}), final: make(chan error, 1), ended: make(chan struct{})}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server := grpc.NewServer()
			p4v1.RegisterP4RuntimeServer(server, mock)
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			setDialFlags(t, globalFlags{Addr: listener.Addr().String(), DeviceID: 1, Election: 1, Insecure: true})
			payload := make([]byte, 60)
			setPacketInput(t, packetInfoPath, 2, hex.EncodeToString(payload))
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			command := &cobra.Command{}
			command.SetContext(ctx)
			done := make(chan error, 1)
			go func() { done <- packetSendCmd.RunE(command, nil) }()
			select {
			case <-mock.half:
			case err := <-done:
				t.Fatalf("packet send exited without a successful half-close: %v", err)
			case <-ctx.Done():
				t.Fatal("packet send did not half-close its stream")
			}
			packet := <-mock.packet
			require.Equal(t, payload, packet.Payload)
			require.Len(t, packet.Metadata, 2)
			metadata := make(map[uint32][]byte)
			for _, field := range packet.Metadata {
				metadata[field.MetadataId] = field.Value
			}
			require.Equal(t, []byte{2}, metadata[1])
			require.Equal(t, []byte{0}, metadata[2])
			select {
			case err := <-done:
				t.Fatalf("packet send exited before the target returned final status: %v", err)
			default:
			}
			switch mode {
			case "success":
				mock.final <- nil
				require.NoError(t, <-done)
			case "target error":
				mock.final <- status.Error(codes.PermissionDenied, "target denied request")
				assert.Equal(t, codes.PermissionDenied, status.Code(<-done))
			case "deadline":
				assert.ErrorIs(t, <-done, context.DeadlineExceeded)
			}
			select {
			case <-mock.ended:
			case <-time.After(time.Second):
				t.Fatal("packet send left its stream open")
			}
		})
	}
}

type packetSummaries chan string

func (out packetSummaries) Write(p []byte) (int, error) {
	select {
	case out <- string(p):
	default:
	}
	return len(p), nil
}

func TestPacketSniff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload []byte
		want    string
	}{
		{"empty", nil, "packet-in: port=[1 35] bytes=0 payload=\n"},
		{"short", []byte{0, 0xab, 0xff}, "packet-in: port=[1 35] bytes=3 payload=00abff\n"},
		{"exactly 16 bytes", []byte("0123456789abcdef"), "packet-in: port=[1 35] bytes=16 payload=30313233343536373839616263646566\n"},
		{"truncated", []byte("0123456789abcdefg"), "packet-in: port=[1 35] bytes=17 payload=30313233343536373839616263646566\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, addr := startDialServer(t)
			setDialFlags(t, globalFlags{Addr: addr, DeviceID: 1, Election: 1, Insecure: true})
			setPacketInput(t, packetInfoPath, 0, "")
			msg := &p4v1.StreamMessageResponse{Update: &p4v1.StreamMessageResponse_Packet{
				Packet: &p4v1.PacketIn{
					Metadata: []*p4v1.PacketMetadata{{MetadataId: 1, Value: []byte{1, 35}}},
					Payload:  tc.payload,
				},
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			out := make(packetSummaries, 1)
			command := &cobra.Command{}
			command.SetContext(ctx)
			command.SetOut(out)
			done := make(chan error, 1)
			go func() { done <- packetSniffCmd.RunE(command, nil) }()

			// Arbitration can finish before the PacketIn handler is registered.
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					_ = mock.PushStreamMessage(msg)
				case line := <-out:
					cancel()
					assert.Equal(t, tc.want, line)
					select {
					case err := <-done:
						require.NoError(t, err)
					case <-time.After(time.Second):
						t.Fatal("packet sniff did not stop on cancellation")
					}
					return
				case err := <-done:
					t.Fatalf("packet sniff exited before printing a summary: %v", err)
				case <-ctx.Done():
					t.Fatal("timed out waiting for a PacketIn summary")
				}
			}
		})
	}
}
