# Upload a file to a device through Proxies

This example uses the public Go SDK to upload one file to an online SPEKTRA
Edge device. It calls the bidirectional gRPC `BrokerService.Connect` method
and selects `BROKER_SERVICE_SCP`. It does not use a REST upload endpoint.

## Before you run the example

- Use the Go version in the SDK's `go.mod` or later. Run the command from the
  root of this checkout. The published `goten-sdk v1.12.2` does not build
  under its declared Go language version. This example needs a checkout
  that pins a corrected release.
- Find the Proxies gRPC endpoint for your environment. Use `host:port` without
  a URL scheme. The client uses TLS and verifies the server certificate.
- Have the project ID, region ID, and device ID of an online device that
  sends a Proxies `Close` after SCP upload, plus a service account key JSON
  file. The account needs
  `services/proxies.edgelq.com/permissions/projects.connect` for the project.
  Keep the key file outside the repository.
- Pick a writable absolute directory on the device. Use a new destination
  for a test upload. A file with the same name can be replaced, and an
  interrupted upload can leave an incomplete file.

## Run the upload

```sh
go run ./examples/cmd/scp-upload \
  -endpoint proxies.apis.edgelq.com:443 \
  -project YOUR_PROJECT_ID \
  -region YOUR_DEVICE_REGION_ID \
  -device YOUR_DEVICE_ID \
  -credentials "$HOME/.config/edgelq/service-account-key.json" \
  -file ./test-payload.txt \
  -remote-dir /tmp/device-upload-test \
  -timeout 2m
```

Replace the example endpoint and IDs with values for your environment.
`-file` must refer to a regular local file. The client sends its base name and
POSIX permission bits. `-remote-dir` is a directory, not the name of the
destination file. `-timeout` sets the connection and transfer deadline and
defaults to two minutes. Use `-help` to list the flags.

If macOS reports `missing LC_UUID`, use the system linker. Set
`CGO_ENABLED=1` and add `-ldflags=-linkmode=external` to the `go run` command.

The client waits for the Proxies open response before it sends SCP config,
file metadata, bounded chunks, file EOF, and end of transfer. It prints
`Upload complete (device reported a clean close).` only after a Proxies
`Close` response. A provider error, gRPC error, deadline, or gRPC EOF without
that response fails the command. If the device ends the stream without a
`Close`, the result is unconfirmed. Check the destination before retrying.

The SCP protocol does not return a checksum or an independent confirmation
of each file's contents. To verify a test upload, read the destination file
back through an authorized device connection and compare it with the original
file. Do not retry an interrupted upload over an important destination
without checking for a partial file first.

See the [Proxies RPC](../../../proxies/proto/v1/broker_service.proto), the
[Proxies messages](../../../proxies/proto/v1/broker_custom.proto), and the
[SCP messages](../../../devices/proto/v1/broker_msgs.proto).
