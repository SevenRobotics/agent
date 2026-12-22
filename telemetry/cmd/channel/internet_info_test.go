package channel

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	stdmsgs "go_agent/telemetry/genproto/ros/std_msgs"
	"google.golang.org/protobuf/proto"
)

func TestInternetProbePublishesUnreachableStatus(t *testing.T) {
	ping := filepath.Join(t.TempDir(), "ping")
	if err := os.WriteFile(ping, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	sample, err := probeInternet(context.Background(), ping, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	wire, err := serializeInternetInfo(sample)
	if err != nil {
		t.Fatal(err)
	}
	var message stdmsgs.String
	if err := proto.Unmarshal(wire, &message); err != nil {
		t.Fatal(err)
	}
	if sample.PingMS != unavailablePingMS || sample.PacketLossPercent != 100 {
		t.Fatalf("unexpected probe status: %s", message.Data)
	}
}

func TestUnavailableInternetMetricsAreNumeric(t *testing.T) {
	sample := internetInfo{
		SignalDBM: wirelessLinkSignalDBM("Not connected."),
		PingMS:    unavailablePingMS, PacketLossPercent: 100,
	}
	wire, err := serializeInternetInfo(sample)
	if err != nil {
		t.Fatal(err)
	}
	var message stdmsgs.String
	if err := proto.Unmarshal(wire, &message); err != nil {
		t.Fatal(err)
	}
	if want := `{"signal_dbm": -127, "ping_ms": -1, "packet_loss_percent": 100}`; message.Data != want {
		t.Fatalf("got %q, want %q", message.Data, want)
	}
	if got := wirelessLinkSignalDBM("Connected to an access point\n\tsignal: -59 dBm\n"); got != -59 {
		t.Fatalf("got signal %d, want -59", got)
	}
}

func TestInternetInfoWireFormat(t *testing.T) {
	ping := filepath.Join(t.TempDir(), "ping")
	if err := os.WriteFile(ping, []byte("#!/bin/sh\necho '64 bytes: icmp_seq=1 ttl=55 time=111.966 ms'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	sample, err := probeInternet(context.Background(), ping, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	sample.SignalDBM = wirelessSignalDBM("wlan0: 0000 60. -59. -90.\nwlan1: 0000 33. -70. -90.")
	wire, err := serializeInternetInfo(sample)
	if err != nil {
		t.Fatal(err)
	}
	var message stdmsgs.String
	if err := proto.Unmarshal(wire, &message); err != nil {
		t.Fatal(err)
	}
	if want := `{"signal_dbm": -59, "ping_ms": 111.966, "packet_loss_percent": 0}`; message.Data != want {
		t.Fatalf("got %q, want %q", message.Data, want)
	}
}
