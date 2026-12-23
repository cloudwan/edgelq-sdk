package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	device "github.com/cloudwan/edgelq-sdk/devices/client/v1/broker"
	proxy "github.com/cloudwan/edgelq-sdk/proxies/client/v1/broker"
	proxyproject "github.com/cloudwan/edgelq-sdk/proxies/resources/v1/project"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func TestRunRejectsMalformedCredentials(t *testing.T) {
	fixture := filepath.Join(t.TempDir(), "malformed.json")
	if err := os.WriteFile(fixture, []byte("not a service-account key"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run(context.Background(), []string{
		"-endpoint", "127.0.0.1:1", "-project", "test-project", "-region", "test-region",
		"-device", "test-device", "-file", fixture, "-remote-dir", "/tmp/test",
		"-credentials", fixture, "-timeout", "200ms",
	})
	if err == nil || err.Error() != "invalid service account credentials in -credentials" {
		t.Fatalf("want a credential error without file contents, got %v", err)
	}
}

func TestUploadOverGRPC(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{name: "empty file"},
		{name: "multiple chunks", data: bytes.Repeat([]byte{0, 0x7f, 0xff}, 50000)},
		{name: "open rejected", want: "channel open rejected: device unavailable"},
		{name: "unexpected first response", want: "unexpected channel open response"},
		{name: "provider error", want: "device reported an upload error: write failed"},
		{name: "missing protocol close", want: "unexpected gRPC EOF before a Proxies Close"},
		{name: "transport error", want: "Unavailable"},
		{name: "canceled while waiting for close", want: "Canceled"},
		{name: "deadline while waiting for close", want: "DeadlineExceeded"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			timeout := 5 * time.Second
			if test.name == "deadline while waiting for close" {
				timeout = 300 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			client := inMemoryBroker(t, func(stream grpc.ServerStream) error {
				req := new(proxy.ConnectRequest)
				if err := stream.RecvMsg(req); err != nil {
					return err
				}
				if !proto.Equal(req.GetOpenRequest(), testOpen()) {
					return fmt.Errorf("wrong open request: %v", req)
				}
				switch test.name {
				case "open rejected":
					return stream.SendMsg(&proxy.ConnectResponse{Message: &proxy.ConnectResponse_ChannelOpenError_{
						ChannelOpenError: &proxy.ConnectResponse_ChannelOpenError{Message: "device unavailable"},
					}})
				case "unexpected first response":
					return stream.SendMsg(closeResponse())
				}
				if err := stream.SendMsg(openResponse()); err != nil {
					return err
				}
				if err := checkUpload(stream, test.data); err != nil {
					return err
				}
				switch test.name {
				case "provider error":
					return stream.SendMsg(&proxy.ConnectResponse{Message: &proxy.ConnectResponse_Error{
						Error: &proxy.Error{Message: "write failed"},
					}})
				case "missing protocol close":
					return nil
				case "transport error":
					return status.Error(codes.Unavailable, "transport stopped")
				case "canceled while waiting for close":
					cancel()
					<-stream.Context().Done()
					return stream.Context().Err()
				case "deadline while waiting for close":
					<-stream.Context().Done()
					return stream.Context().Err()
				default:
					return stream.SendMsg(closeResponse())
				}
			})

			file := uploadFile{Reader: bytes.NewReader(test.data), name: "fixture.bin", size: int64(len(test.data)), mode: 0o640}
			err := upload(ctx, client, testOpen(), "/tmp/lq-test", file)
			if test.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want error containing %q, got %v", test.want, err)
			}
		})
	}
}

func checkUpload(stream grpc.ServerStream, data []byte) error {
	next := func() (*device.SCPService, error) {
		req := new(proxy.ConnectRequest)
		if err := stream.RecvMsg(req); err != nil {
			return nil, err
		}
		if req.GetData() == nil {
			return nil, fmt.Errorf("expected SCP payload, got %T", req.GetMessage())
		}
		msg := new(device.SCPService)
		return msg, proto.Unmarshal(req.GetData().GetBytes(), msg)
	}
	expect := func(want *device.SCPService) error {
		got, err := next()
		if err != nil {
			return err
		}
		if !proto.Equal(got, want) {
			return fmt.Errorf("want %v, got %v", want, got)
		}
		return nil
	}
	if err := expect(&device.SCPService{Msg: &device.SCPService_Config{Config: &device.SCPService_Configure{
		Direction: device.SCPService_Configure_UPLOAD, Path: "/tmp/lq-test",
	}}}); err != nil {
		return err
	}
	if err := expect(&device.SCPService{Msg: &device.SCPService_File{File: &device.SCPService_CreateFile{
		Msg: &device.SCPService_CreateFile_Init{Init: &device.SCPService_CreateFile_Initialize{
			Path: "fixture.bin", Size: uint64(len(data)), Mode: 0o640,
		}},
	}}}); err != nil {
		return err
	}
	for data := data; len(data) != 0; {
		msg, err := next()
		if err != nil {
			return err
		}
		chunk := msg.GetFile().GetData()
		if len(chunk) == 0 || len(chunk) > 65536 || !bytes.HasPrefix(data, chunk) {
			return errors.New("wrong SCP chunk bytes or size")
		}
		data = data[len(chunk):]
	}
	if err := expect(&device.SCPService{Msg: &device.SCPService_File{File: &device.SCPService_CreateFile{
		Msg: &device.SCPService_CreateFile_Eof{Eof: true},
	}}}); err != nil {
		return err
	}
	return expect(&device.SCPService{Msg: &device.SCPService_Eot{Eot: true}})
}

func inMemoryBroker(t *testing.T, handler func(grpc.ServerStream) error) proxy.BrokerServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "ntt.proxies.v1.BrokerService",
		HandlerType: (*interface{})(nil),
		Streams: []grpc.StreamDesc{{
			StreamName: "Connect", ClientStreams: true, ServerStreams: true,
			Handler: func(_ any, stream grpc.ServerStream) error { return handler(stream) },
		}},
	}, struct{}{})
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///test-broker",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return proxy.NewBrokerServiceClient(conn)
}

func testOpen() *proxy.ConnectRequest_OpenRequest {
	return &proxy.ConnectRequest_OpenRequest{
		Project: proxyproject.NewNameBuilder().SetId("test-project").Name(), RegionId: "test-region",
		ServiceDomain: "devices.edgelq.com", Name: "to-device",
		ProviderName: "projects/test-project/regions/test-region/devices/test-device", Service: "BROKER_SERVICE_SCP",
	}
}

func openResponse() *proxy.ConnectResponse {
	return &proxy.ConnectResponse{Message: &proxy.ConnectResponse_OpenResponse_{
		OpenResponse: &proxy.ConnectResponse_OpenResponse{},
	}}
}

func closeResponse() *proxy.ConnectResponse {
	return &proxy.ConnectResponse{Message: &proxy.ConnectResponse_Close{Close: &proxy.Close{}}}
}

func TestUploadInterruptsTheOtherDirectionOnFailure(t *testing.T) {
	fail := errors.New("fixture failure")
	for _, test := range []struct {
		name string
		file uploadFile
		send func(context.Context) error
		recv func(context.Context) (*proxy.ConnectResponse, error)
		want string
	}{
		{
			name: "send error", file: uploadFile{Reader: strings.NewReader("")},
			send: func(context.Context) error { return fail }, want: "send SCP payload: fixture failure",
		},
		{
			name: "local read error", file: uploadFile{Reader: failingReader{fail}},
			send: func(context.Context) error { return nil }, want: "read local file: fixture failure",
		},
		{
			name: "premature provider close", file: uploadFile{Reader: strings.NewReader("")},
			send: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
			recv: func(context.Context) (*proxy.ConnectResponse, error) { return closeResponse(), nil },
			want: "device closed the channel before end of transfer",
		},
		{
			name: "provider error during send", file: uploadFile{Reader: strings.NewReader("")},
			send: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
			recv: func(context.Context) (*proxy.ConnectResponse, error) {
				return &proxy.ConnectResponse{Message: &proxy.ConnectResponse_Error{Error: &proxy.Error{Message: "write failed"}}}, nil
			},
			want: "device reported an upload error: write failed",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			stream := &faultStream{send: test.send, recv: test.recv}
			err := upload(ctx, faultClient{stream: stream}, testOpen(), "/tmp/test", test.file)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want error containing %q, got %v", test.want, err)
			}
			if ctx.Err() != nil {
				t.Fatalf("upload hung until deadline: %v", err)
			}
		})
	}
}

type faultClient struct {
	proxy.BrokerServiceClient
	stream *faultStream
}

func (c faultClient) Connect(ctx context.Context, _ ...grpc.CallOption) (proxy.ConnectClientStream, error) {
	c.stream.ctx = ctx
	return c.stream, nil
}

type faultStream struct {
	proxy.ConnectClientStream
	ctx    context.Context
	opened bool
	send   func(context.Context) error
	recv   func(context.Context) (*proxy.ConnectResponse, error)
}

func (s *faultStream) Send(req *proxy.ConnectRequest) error {
	if req.GetOpenRequest() != nil {
		return nil
	}
	return s.send(s.ctx)
}

func (s *faultStream) Recv() (*proxy.ConnectResponse, error) {
	if !s.opened {
		s.opened = true
		return openResponse(), nil
	}
	if s.recv != nil {
		return s.recv(s.ctx)
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }
