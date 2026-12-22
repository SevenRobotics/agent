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
	unavailableSignalDBM      = -127
	unavailablePingMS         = -1
)

type internetInfo struct {
	SignalDBM         int     `json:"signal_dbm"`
	PingMS            float64 `json:"ping_ms"`
	PacketLossPercent int     `json:"packet_loss_percent"`
}

var pingTime = regexp.MustCompile(`\btime[=<]([0-9]+(?:\.[0-9]+)?)\s+ms\b`)

func superviseInternetInfo(ctx context.Context, broker config.RMQConfig, route config.RMQClientConfig, target string) {
	probeCtx, cancel := context.WithCancel(ctx)
	samples := make(chan internetInfo)
	done := make(chan struct{})
	go func() {
		defer close(done)
		collectInternetInfo(probeCtx, target, samples)
	}()
	defer func() {
		cancel()
		<-done
	}()

	var delay time.Duration
	for ctx.Err() == nil {
		started := time.Now()
		err := runInternetInfo(ctx, broker, route, samples)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= stablePeriod {
			delay = 0
		}
		var wait time.Duration
		delay, wait = backoff(delay)
		log.Printf("Internet telemetry stopped: %v. Retry in %s", err, wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func collectInternetInfo(ctx context.Context, target string, samples chan<- internetInfo) {
	ticker := time.NewTicker(internetPingInterval)
	defer ticker.Stop()
	var lastError string
	for ctx.Err() == nil {
		// A zero-capacity handoff drops measurements while the publisher is unavailable.
		sample, err := probeInternet(ctx, "ping", target)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			lastError = ""
			select {
			case samples <- sample:
			default:
			}
		} else if err.Error() != lastError {
			lastError = err.Error()
			log.Printf("Internet probe failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runInternetInfo(ctx context.Context, broker config.RMQConfig, route config.RMQClientConfig, samples <-chan internetInfo) error {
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
	log.Printf("Outbound pipeline ready topic=%q", internetInfoTopic)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-session.Closed:
			return fmt.Errorf("RabbitMQ channel closed: %v", err)
		case sample := <-samples:
			if err := publisher.Send(sample); err != nil {
				return fmt.Errorf("publish internet status: %w", err)
			}
		}
	}
}

func probeInternet(ctx context.Context, ping, target string) (internetInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, internetPingTimeout)
	defer cancel()
	sample := internetInfo{SignalDBM: unavailableSignalDBM, PingMS: unavailablePingMS, PacketLossPercent: 100}
	cmd := exec.CommandContext(probeCtx, ping, "-n", "-c", "1", target)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return sample, ctx.Err()
	}
	sample.SignalDBM = readWirelessSignalDBM(ctx)
	if err == nil {
		sample.PacketLossPercent = 0
		if match := pingTime.FindSubmatch(output); match != nil {
			if latency, err := strconv.ParseFloat(string(match[1]), 64); err == nil {
				sample.PingMS = latency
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

func readWirelessSignalDBM(ctx context.Context) int {
	probeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	signal := unavailableSignalDBM
	if devices, err := exec.CommandContext(probeCtx, "iw", "dev").Output(); err == nil {
		for _, line := range strings.Split(string(devices), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 || fields[0] != "Interface" {
				continue
			}
			if link, err := exec.CommandContext(probeCtx, "iw", "dev", fields[1], "link").Output(); err == nil {
				signal = max(signal, wirelessLinkSignalDBM(string(link)))
			}
		}
	}
	if signal == unavailableSignalDBM {
		if wireless, err := os.ReadFile("/proc/net/wireless"); err == nil {
			signal = wirelessSignalDBM(string(wireless))
		}
	}
	return signal
}

func wirelessLinkSignalDBM(link string) int {
	for _, line := range strings.Split(link, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "signal:" && fields[2] == "dBm" {
			if signal, err := strconv.Atoi(fields[1]); err == nil && signal < 0 {
				return signal
			}
		}
	}
	return unavailableSignalDBM
}

func wirelessSignalDBM(wireless string) int {
	strongest := unavailableSignalDBM
	for _, line := range strings.Split(wireless, "\n") {
		_, stats, ok := strings.Cut(line, ":")
		fields := strings.Fields(stats)
		if !ok || len(fields) < 3 {
			continue
		}
		level, err := strconv.Atoi(strings.TrimSuffix(fields[2], "."))
		if err == nil && level < 0 {
			strongest = max(strongest, level)
		}
	}
	return strongest
}

func serializeInternetInfo(sample internetInfo) ([]byte, error) {
	data, err := json.Marshal(sample)
	if err != nil {
		return nil, err
	}
	// These fields contain only numbers, so spacing the JSON separators
	// cannot change any field value.
	formatted := strings.NewReplacer(":", ": ", ",", ", ").Replace(string(data))
	return proto.Marshal(&stdmsgs.String{Data: formatted})
}
