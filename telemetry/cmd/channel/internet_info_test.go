package channel

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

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
	var decoded internetInfo
	if err := json.Unmarshal([]byte(message.Data), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Reachable || decoded.Target != "192.0.2.1" ||
		decoded.CheckedAt.IsZero() || decoded.CheckedAt.Location() != time.UTC {
		t.Fatalf("unexpected probe status: %+v", decoded)
	}
}
