// Command scp-upload sends one file to a SPEKTRA Edge device through Proxies.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	device "github.com/cloudwan/edgelq-sdk/devices/client/v1/broker"
	proxy "github.com/cloudwan/edgelq-sdk/proxies/client/v1/broker"
	proxyproject "github.com/cloudwan/edgelq-sdk/proxies/resources/v1/project"
	"golang.org/x/oauth2/google"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/oauth"
	"google.golang.org/protobuf/proto"
)

const chunkSize = 64 * 1024

type uploadFile struct {
	io.Reader
	name string
	size int64
	mode os.FileMode
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:])
	stop()
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("Upload complete (device reported a clean close).")
}

func run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("scp-upload", flag.ContinueOnError)
	endpoint := flags.String("endpoint", "", "Proxies gRPC endpoint (host:port)")
	project := flags.String("project", "", "Project ID")
	region := flags.String("region", "", "Device region ID")
	deviceID := flags.String("device", "", "Device ID")
	local := flags.String("file", "", "Local file to upload")
	remoteDir := flags.String("remote-dir", "", "Absolute destination directory on the device")
	keyFile := flags.String("credentials", "", "Path to a service account key JSON file")
	timeout := flags.Duration("timeout", 2*time.Minute, "Deadline for the connection and transfer")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional argument")
	}
	for _, field := range []struct{ name, value string }{
		{"project", *project}, {"region", *region}, {"device", *deviceID},
	} {
		if field.value == "" || field.value == "." || field.value == ".." ||
			strings.ContainsAny(field.value, "/\\ \t\r\n\x00") {
			return fmt.Errorf("-%s must be a single resource ID", field.name)
		}
	}
	host, port, err := net.SplitHostPort(*endpoint)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" || portErr != nil || portNumber == 0 ||
		strings.ContainsAny(host, "/\\ \t\r\n\x00") {
		return errors.New("-endpoint must be a host and numeric port")
	}
	if !path.IsAbs(*remoteDir) || strings.ContainsRune(*remoteDir, 0) {
		return errors.New("-remote-dir must be an absolute path on the device")
	}
	if *local == "" || *keyFile == "" || *timeout <= 0 {
		return errors.New("provide -file, -credentials, and a positive -timeout")
	}

	// Check before opening so an ordinary named pipe cannot block the command.
	info, err := os.Stat(*local)
	if err != nil {
		return fmt.Errorf("stat local file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("-file must be a regular file")
	}
	f, err := os.Open(*local)
	if err != nil {
		return fmt.Errorf("open local file: %w", err)
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return fmt.Errorf("stat opened file: %w", err)
	}
	name := filepath.Base(*local)
	if !info.Mode().IsRegular() || strings.ContainsAny(name, "/\\\x00") {
		return errors.New("-file must refer to a regular file with a valid destination name")
	}
	file := uploadFile{Reader: f, name: name, size: info.Size(), mode: info.Mode().Perm()}

	keyInfo, err := os.Stat(*keyFile)
	if err != nil || !keyInfo.Mode().IsRegular() {
		return errors.New("-credentials must refer to a regular service account key file")
	}
	keyJSON, err := os.ReadFile(*keyFile)
	if err != nil {
		return errors.New("could not read service account credentials from -credentials")
	}
	// gRPC otherwise waits until the first request to parse this JSON.
	account, err := google.JWTConfigFromJSON(keyJSON)
	if err != nil || account.Email == "" || len(account.PrivateKey) == 0 {
		return errors.New("invalid service account credentials in -credentials")
	}
	key, err := oauth.NewJWTAccessFromKey(keyJSON)
	if err != nil {
		return errors.New("could not load service account credentials from -credentials")
	}
	conn, err := grpc.NewClient(*endpoint,
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})),
		grpc.WithPerRPCCredentials(key),
	)
	if err != nil {
		return fmt.Errorf("configure Proxies connection: %w", err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	open := &proxy.ConnectRequest_OpenRequest{
		Project:       proxyproject.NewNameBuilder().SetId(*project).Name(),
		RegionId:      *region,
		ServiceDomain: "devices.edgelq.com",
		Name:          "to-device",
		ProviderName:  "projects/" + *project + "/regions/" + *region + "/devices/" + *deviceID,
		Service:       device.BrokerServiceType_BROKER_SERVICE_SCP.String(),
	}
	return upload(ctx, proxy.NewBrokerServiceClient(conn), open, *remoteDir, file)
}

func upload(ctx context.Context, client proxy.BrokerServiceClient, open *proxy.ConnectRequest_OpenRequest, remoteDir string, file uploadFile) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := client.Connect(ctx)
	if err != nil {
		return fmt.Errorf("start Connect: %w", err)
	}
	if err := stream.Send(&proxy.ConnectRequest{Message: &proxy.ConnectRequest_OpenRequest_{OpenRequest: open}}); err != nil {
		return fmt.Errorf("send channel open request: %w", err)
	}
	first, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("receive channel open response: %w", err)
	}
	switch {
	case first.GetChannelOpenError() != nil:
		return fmt.Errorf("channel open rejected: %s", first.GetChannelOpenError().GetMessage())
	case first.GetOpenResponse() == nil:
		return fmt.Errorf("unexpected channel open response: %T", first.GetMessage())
	}

	eotStarted := make(chan struct{})
	received := make(chan error, 1)
	go func() {
		err := receiveClose(stream)
		if err == nil {
			// A valid Close can arrive before Send(eot) returns.
			select {
			case <-eotStarted:
			default:
				err = errors.New("device closed the channel before end of transfer")
			}
		}
		received <- err
		if err != nil {
			cancel()
		}
	}()

	sendErr := sendFile(ctx, stream, remoteDir, file)
	if sendErr == nil {
		close(eotStarted)
		sendErr = sendPayload(stream, &device.SCPService{Msg: &device.SCPService_Eot{Eot: true}})
	}
	// If gRPC Send returns EOF, Recv still has the remote status.
	if sendErr != nil && !errors.Is(sendErr, io.EOF) {
		cancel()
	}
	if err := errors.Join(sendErr, <-received); err != nil {
		return err
	}
	return stream.CloseSend()
}

func sendFile(ctx context.Context, stream proxy.ConnectClientStream, remoteDir string, file uploadFile) error {
	err := sendPayload(stream, &device.SCPService{Msg: &device.SCPService_Config{Config: &device.SCPService_Configure{
		Direction: device.SCPService_Configure_UPLOAD,
		Path:      remoteDir,
	}}})
	if err != nil {
		return err
	}
	sendFileFrame := func(frame *device.SCPService_CreateFile) error {
		return sendPayload(stream, &device.SCPService{Msg: &device.SCPService_File{File: frame}})
	}
	err = sendFileFrame(&device.SCPService_CreateFile{Msg: &device.SCPService_CreateFile_Init{Init: &device.SCPService_CreateFile_Initialize{
		Path: file.name,
		Size: uint64(file.size),
		Mode: uint32(file.mode),
	}}})
	if err != nil {
		return err
	}

	buf := make([]byte, chunkSize)
	remaining := file.size
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := file.Read(buf)
		if readErr != nil && readErr != io.EOF {
			return fmt.Errorf("read local file: %w", readErr)
		}
		remaining -= int64(n)
		if remaining < 0 || (readErr == io.EOF && remaining != 0) {
			return errors.New("local file size changed during upload")
		}
		if n > 0 {
			if err := sendFileFrame(&device.SCPService_CreateFile{Msg: &device.SCPService_CreateFile_Data{Data: buf[:n]}}); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			return sendFileFrame(&device.SCPService_CreateFile{Msg: &device.SCPService_CreateFile_Eof{Eof: true}})
		}
	}
}

func sendPayload(stream proxy.ConnectClientStream, message *device.SCPService) error {
	payload, err := proto.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode SCP payload: %w", err)
	}
	if err := stream.Send(&proxy.ConnectRequest{Message: &proxy.ConnectRequest_Data{Data: &proxy.Data{Bytes: payload}}}); err != nil {
		return fmt.Errorf("send SCP payload: %w", err)
	}
	return nil
}

func receiveClose(stream proxy.ConnectClientStream) error {
	for {
		response, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return errors.New("unexpected gRPC EOF before a Proxies Close")
		}
		if err != nil {
			return fmt.Errorf("receive Proxies response: %w", err)
		}
		switch message := response.GetMessage().(type) {
		case *proxy.ConnectResponse_Close:
			return nil
		case *proxy.ConnectResponse_Error:
			return fmt.Errorf("device reported an upload error: %s", message.Error.GetMessage())
		case *proxy.ConnectResponse_Data, *proxy.ConnectResponse_Ack, *proxy.ConnectResponse_Pong:
		default:
			return fmt.Errorf("unexpected Proxies response: %T", message)
		}
	}
}
