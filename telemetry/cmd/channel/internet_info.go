package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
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
	Target    string    `json:"target"`
	Reachable bool      `json:"reachable"`
	CheckedAt time.Time `json:"checked_at"`
}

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
	sample := internetInfo{Target: target, CheckedAt: time.Now().UTC()}
	err := exec.CommandContext(probeCtx, ping, "-n", "-c", "1", target).Run()
	if ctx.Err() != nil {
		return sample, ctx.Err()
	}
	if err == nil {
		sample.Reachable = true
		return sample, nil
	}
	var exitErr *exec.ExitError
	if errors.Is(probeCtx.Err(), context.DeadlineExceeded) ||
		(errors.As(err, &exitErr) && exitErr.ExitCode() == 1) {
		return sample, nil
	}
	return sample, fmt.Errorf("ping %s: %w", target, err)
}

func serializeInternetInfo(sample internetInfo) ([]byte, error) {
	data, err := json.Marshal(sample)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(&stdmsgs.String{Data: string(data)})
}
