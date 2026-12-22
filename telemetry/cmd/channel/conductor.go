package channel

import (
	"context"
	"errors"
	"fmt"
	"github.com/bluenviron/goroslib/v2/pkg/apimaster"
	"github.com/bluenviron/goroslib/v2/pkg/apislave"
	"go_agent/config"
	"go_agent/publishers/rmq"
	"go_agent/telemetry/cmd/inbound"
	"go_agent/utils"
	"log"
	"math/rand"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

func normalizeAgentID(agentID string) string {
	normalized := strings.ToLower(strings.TrimSpace(agentID))
	if normalized == "" {
		return ""
	}

	normalized = strings.ReplaceAll(normalized, "_", "")
	normalized = strings.ReplaceAll(normalized, "-", "")

	if strings.HasPrefix(normalized, "amr") {
		suffix := strings.TrimPrefix(normalized, "amr")
		suffix = strings.TrimPrefix(suffix, ".")
		if id, err := strconv.Atoi(suffix); err == nil {
			return fmt.Sprintf("amr.%03d", id)
		}
	}

	return normalized
}

func exchangeName(agentID string) string {
	return normalizeAgentID(agentID) + ".exchange"
}

func topicRouteName(topic string) string {
	return strings.Trim(strings.TrimSpace(topic), ".")
}

func routingKey(agentID, topic string) string {
	return normalizeAgentID(agentID) + "." + topicRouteName(topic)
}

func queueName(agentID, topic string) string {
	return routingKey(agentID, topic) + ".q"
}

type workerSpec struct {
	kind string
	run  func(context.Context) error
}
type worker struct {
	kind    string
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
	started time.Time
	retry   time.Time
	delay   time.Duration
	stopBy  time.Time
}

const stablePeriod = 30 * time.Second
const shutdownTimeout = 15 * time.Second

var errShutdownTimeout = errors.New("worker shutdown exceeded 15 seconds")

func backoff(previous time.Duration) (time.Duration, time.Duration) {
	limit := min(max(time.Second, previous*2), 30*time.Second)
	return limit, max(time.Second, limit/2+time.Duration(rand.Int63n(int64(limit/2)+1)))
}
func stopWorkers(workers map[string]*worker) error {
	deadline := time.NewTimer(shutdownTimeout)
	defer deadline.Stop()
	for _, w := range workers {
		if w.cancel != nil {
			w.cancel()
		}
	}
	for _, w := range workers {
		if w.done != nil {
			select {
			case <-w.done:
			case <-deadline.C:
				return errShutdownTimeout
			}
		}
	}
	return nil
}

// Only the supervisor accesses the registry. Closing done publishes the worker's result.
func reconcile(ctx context.Context, workers map[string]*worker, wanted map[string]workerSpec, wake chan<- struct{}) error {
	for key, w := range workers {
		spec, ok := wanted[key]
		if !ok || spec.kind != w.kind || !w.stopBy.IsZero() {
			if w.done != nil {
				if w.stopBy.IsZero() {
					w.stopBy = time.Now().Add(shutdownTimeout)
					w.cancel()
				}
				select {
				case <-w.done:
				default:
					if !time.Now().Before(w.stopBy) {
						return fmt.Errorf("%w: %s", errShutdownTimeout, key)
					}
					continue
				}
			}
			delete(workers, key)
			log.Printf("Stopped worker %q", key)
			continue
		}
		if w.done != nil {
			select {
			case <-w.done:
				w.cancel()
				w.cancel = nil
				w.done = nil
				if time.Since(w.started) >= stablePeriod {
					w.delay = 0
				}
				var wait time.Duration
				w.delay, wait = backoff(w.delay)
				w.retry = time.Now().Add(wait)
				log.Printf("Worker %q stopped: %v. Retrying in %s", key, w.err, wait)
			default:
			}
		}
	}
	for key, spec := range wanted {
		w := workers[key]
		if w == nil {
			w = &worker{kind: spec.kind}
			workers[key] = w
		}
		if w.done != nil || time.Now().Before(w.retry) {
			continue
		}
		child, cancel := context.WithCancel(ctx)
		w.cancel = cancel
		w.done = make(chan struct{})
		w.started = time.Now()
		go func(w *worker, run func(context.Context) error) {
			defer func() {
				if failure := recover(); failure != nil {
					w.err = fmt.Errorf("worker panic (%T)\n%s", failure, debug.Stack())
				}
				close(w.done)
				select {
				case wake <- struct{}{}:
				default:
				}
			}()
			w.err = run(child)
		}(w, spec.run)
	}
	return nil
}

func Supervise(ctx context.Context, node config.RosNodeConfig, broker config.RMQConfig, telemetry config.TelemetryTopicsConfig, receivers config.RMQInboundConfig, state *utils.GeneratorState) error {
	if normalizeAgentID(node.AgentID) == "" {
		return errors.New("agent_id is required")
	}
	finder := utils.NewBuilder("ros-rmq", nil)
	if !finder.Generated {
		return errors.New("pipeline builders unavailable")
	}
	inputs := map[string]workerSpec{}
	var topics []string
	var internetTarget string
	for _, topic := range telemetry.Topics {
		if topic != internetInfoTopic {
			topics = append(topics, topic)
			continue
		}
		target := telemetry.InternetPingTarget
		if target == "" {
			target = defaultInternetPingTarget
		}
		if _, err := netip.ParseAddr(target); err != nil {
			return fmt.Errorf("internet_ping_target must be an IP address: %w", err)
		}
		internetTarget = target
	}
	for _, cfg := range receivers.Receivers {
		if !cfg.Enabled {
			continue
		}
		key := "inbound:" + cfg.Name
		if _, ok := inputs[key]; ok {
			return fmt.Errorf("duplicate receiver %q", cfg.Name)
		}
		r, err := inbound.NewReceiver(broker, node, cfg)
		if err != nil {
			return err
		}
		inputs[key] = workerSpec{cfg.MessageType, r.Run}
		log.Printf("Inbound receiver %s enabled queue=%q ros_topic=%q", cfg.Name, cfg.Queue, cfg.RosTopic)
	}
	if internetTarget != "" {
		internetCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			route := outboundPublisherConfig(node.AgentID, strings.TrimPrefix(internetInfoTopic, "/"))
			superviseInternetInfo(internetCtx, broker, route, internetTarget)
		}()
		defer func() {
			cancel()
			<-done
		}()
	}
	if len(topics) == 0 && len(inputs) == 0 {
		<-ctx.Done()
		return nil
	}
	httpClient := &http.Client{Timeout: 5 * time.Second}
	defer httpClient.CloseIdleConnections()
	master := apimaster.NewClient(node.Address, node.Name, httpClient)
	identity := apislave.NewClient(node.Address, node.Name, httpClient)
	var delay time.Duration
	for ctx.Err() == nil {
		started := time.Now()
		err := func() (result error) {
			generation, cancel := context.WithCancel(ctx)
			defer cancel()
			health, err := rmq.Open(generation, broker)
			if err != nil {
				return fmt.Errorf("RabbitMQ connect: %w", err)
			}
			defer health.Close()
			workers := map[string]*worker{}
			defer func() {
				cancel()
				if errors.Is(result, errShutdownTimeout) {
					return
				}
				if err := stopWorkers(workers); err != nil {
					result = err
				}
			}()
			wake := make(chan struct{}, 1)
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			var masterPID int
			status := map[string]string{}
			for generation.Err() == nil {
				if err := health.Probe(); err != nil {
					return fmt.Errorf("RabbitMQ probe: %w", err)
				}
				pid, err := identity.GetPid()
				if err != nil {
					return fmt.Errorf("ROS master identity: %w", err)
				}
				if masterPID != 0 && pid != masterPID {
					return errors.New("ROS master restarted")
				}
				published, err := master.GetPublishedTopics("")
				if err != nil {
					return fmt.Errorf("ROS discovery: %w", err)
				}
				if masterPID == 0 {
					log.Printf("ROS master and RabbitMQ ready master_pid=%d", pid)
					started = time.Now()
				}
				masterPID = pid
				wanted := desiredWorkers(node, broker, topics, state, finder, inputs, published, status)
				if generation.Err() != nil {
					return generation.Err()
				}
				if err := reconcile(generation, workers, wanted, wake); err != nil {
					return err
				}
				select {
				case <-generation.Done():
					return generation.Err()
				case err := <-health.Closed:
					return fmt.Errorf("RabbitMQ health channel closed: %v", err)
				case <-wake:
				case <-ticker.C:
				}
			}
			return generation.Err()
		}()
		if errors.Is(err, errShutdownTimeout) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(started) >= stablePeriod {
			delay = 0
		}
		var wait time.Duration
		delay, wait = backoff(delay)
		log.Printf("Waiting for dependencies: %v. Retry in %s", err, wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
	return nil
}
func desiredWorkers(node config.RosNodeConfig, broker config.RMQConfig, topics []string, state *utils.GeneratorState, finder utils.BuilderFinder, inputs map[string]workerSpec, published [][]string, status map[string]string) map[string]workerSpec {
	types := map[string]string{}
	for _, entry := range published {
		if len(entry) == 2 {
			types[entry[0]] = entry[1]
		}
	}
	wanted := map[string]workerSpec{}
	for k, v := range inputs {
		wanted[k] = v
	}
	for _, topic := range topics {
		typ := types[topic]
		pkg, msg, ok := strings.Cut(typ, "/")
		reason := "waiting for ROS publisher"
		if _, supported := state.RosMsgPkgs[pkg][msg]; ok && supported {
			builder, err := finder.GetBuilderFromName(msg)
			if err == nil {
				name := strings.ReplaceAll(strings.TrimPrefix(topic, "/"), "/", ".")
				conf := config.RRPipelineConfig{
					Name: name, RMQConnConfig: broker,
					RMQPubConfig: outboundPublisherConfig(node.AgentID, name),
					SubConfig: config.RosSubscriberConfig{
						Topic: topic, Name: name + "_sub",
						Node: config.RosNodeConfig{Name: strings.ReplaceAll(name, ".", "_") + "_node", Address: node.Address},
					},
				}
				wanted["outbound:"+topic] = workerSpec{typ, func(ctx context.Context) error { return builder.RunPipeline(ctx, conf) }}
				reason = typ
			} else {
				reason = err.Error()
			}
		} else if typ != "" {
			reason = "unsupported type " + typ
		}
		if status[topic] != reason {
			log.Printf("Outbound topic %q: %s", topic, reason)
			status[topic] = reason
		}
	}

	return wanted
}

func outboundPublisherConfig(agentID, topic string) config.RMQClientConfig {
	return config.RMQClientConfig{
		Exchange: exchangeName(agentID), Topic: queueName(agentID, topic),
		RoutingKey: routingKey(agentID, topic), Durable: true,
	}
}
