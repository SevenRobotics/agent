package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go_agent/config"
	"go_agent/publishers/rmq"
	stdmsgs "go_agent/telemetry/genproto/ros/std_msgs"
	"google.golang.org/protobuf/proto"
)

const (
	internetInfoTopic         = "/internet_info"
	defaultInternetPingTarget = "1.1.1.1"
	internetPingInterval      = 5 * time.Second
	internetPingTimeout       = 2 * time.Second
)

type internetInfo struct {
	SignalDBM         *int     `json:"signal_dbm"`
	PingMS            *float64 `json:"ping_ms"`
	PacketLossPercent int      `json:"packet_loss_percent"`
}

var pingTime = regexp.MustCompile(`\btime[=<]([0-9]+(?:\.[0-9]+)?)\s+ms\b`)

func runInternetInfo(ctx context.Context, broker config.RMQConfig, route config.RMQClientConfig, target string) error {
	ping, err := exec.LookPath("ping")
	if err != nil {
		return fmt.Errorf("internet probe requires ping: %w", err)
	}
	session, err := rmq.Open(ctx, broker)
	if err != nil {
		return err
	}
	defer session.Close()

	route.Ctx = ctx
	publisher, err := rmq.NewRMQPublisher[internetInfo](route, session)
	if err != nil {
		return err
	}
	publisher.SetSerializer(serializeInternetInfo)
	log.Printf("Outbound pipeline ready topic=%q ping_target=%q", internetInfoTopic, target)
	ticker := time.NewTicker(internetPingInterval)
	defer ticker.Stop()

	for {
		sample, err := probeInternet(ctx, ping, target)
		if err != nil {
			return err
		}
		if err := publisher.Send(sample); err != nil {
			return fmt.Errorf("publish internet status: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-session.Closed:
			return fmt.Errorf("RabbitMQ channel closed: %v", err)
		case <-ticker.C:
		}
	}
}

func probeInternet(ctx context.Context, ping, target string) (internetInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, internetPingTimeout)
	defer cancel()
	sample := internetInfo{PacketLossPercent: 100}
	if wireless, err := os.ReadFile("/proc/net/wireless"); err == nil {
		sample.SignalDBM = wirelessSignalDBM(string(wireless))
	}
	cmd := exec.CommandContext(probeCtx, ping, "-n", "-c", "1", target)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return sample, ctx.Err()
	}
	if err == nil {
		sample.PacketLossPercent = 0
		if match := pingTime.FindSubmatch(output); match != nil {
			if latency, err := strconv.ParseFloat(string(match[1]), 64); err == nil {
				sample.PingMS = &latency
			}
		}
		return sample, nil
	}
	var exitErr *exec.ExitError
	if errors.Is(probeCtx.Err(), context.DeadlineExceeded) ||
		(errors.As(err, &exitErr) && exitErr.ExitCode() == 1) {
		return sample, nil
	}
	return sample, fmt.Errorf("ping %s: %w", target, err)
}

func wirelessSignalDBM(wireless string) *int {
	var strongest *int
	for _, line := range strings.Split(wireless, "\n") {
		_, stats, ok := strings.Cut(line, ":")
		fields := strings.Fields(stats)
		if !ok || len(fields) < 3 {
			continue
		}
		level, err := strconv.Atoi(strings.TrimSuffix(fields[2], "."))
		if err == nil && level < 0 && (strongest == nil || level > *strongest) {
			strongest = &level
		}
	}
	return strongest
}

func serializeInternetInfo(sample internetInfo) ([]byte, error) {
	data, err := json.Marshal(sample)
	if err != nil {
		return nil, err
	}
	// These fields contain only numbers or null, so spacing the JSON separators
	// cannot change any field value.
	formatted := strings.NewReplacer(":", ": ", ",", ", ").Replace(string(data))
	return proto.Marshal(&stdmsgs.String{Data: formatted})
}
