package main

import (
	"context"
	"flag"
	"go_agent/config"
	"go_agent/telemetry/cmd/channel"
	"go_agent/telemetry/gengo/ros/converter"
	"go_agent/utils"
	"io/fs"
	"log"
	"os/signal"
	"syscall"

	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"

	"strings"

	"gopkg.in/yaml.v2"
)

var genState utils.GeneratorState

type GeneratedFilesInfo struct {
	ProtoDir     string
	GoDir        string
	ConverterDir string
	ConfigDir    string
}

func NewGen() *GeneratedFilesInfo {
	defaultOutputDir := "genproto/ros/"
	goOutputDir := "gengo/ros/"
	converterDir := "gengo/ros/converter/"
	configDir := "../config/"
	return &GeneratedFilesInfo{
		GoDir:        goOutputDir,
		ConverterDir: converterDir,
		ProtoDir:     defaultOutputDir,
		ConfigDir:    configDir,
	}
}

// flock is released by the kernel even when systemd kills a stuck process.
func lockInstance() (*os.File, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir = filepath.Join(dir, "amr-telemetry")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "agent.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func buildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
	}
	return "unknown"
}

func main() {
	g := NewGen()

	//scan and fill generated state
	genState = utils.GeneratorState{}
	genState.RosMsgPkgs = map[string]map[string]interface{}{}

	_, b, _, _ := runtime.Caller(0)
	basepath := filepath.Dir(b)

	configDir := flag.String("config-dir", filepath.Join(basepath, g.ConfigDir), "configuration directory")
	protoDir := flag.String("proto-dir", filepath.Join(basepath, g.ProtoDir), "generated protobuf directory")
	flag.Parse()
	lock, err := lockInstance()
	if err != nil {
		log.Fatalf("Cannot acquire agent instance lock: %v", err)
	}
	defer lock.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := filepath.WalkDir(*protoDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".pb.go") {
			return nil
		}
		pkg := filepath.Base(filepath.Dir(path))
		if genState.RosMsgPkgs[pkg] == nil {
			genState.RosMsgPkgs[pkg] = map[string]interface{}{}
		}
		genState.RosMsgPkgs[pkg][strings.TrimSuffix(d.Name(), ".pb.go")] = struct{}{}
		return nil
	}); err != nil {
		log.Fatalf("Read generated protobuf inventory: %v", err)
	}

	if len(genState.RosMsgPkgs) == 0 {
		log.Fatalf("Failed to collect generated output info")
	}

	if !converter.AssignBuilder() {
		log.Fatalf("Pipeline builder utility not assigned")
	}

	config_path := filepath.Join(*configDir, "rmq_config.yml")
	f, err := os.Open(config_path)
	if err != nil {
		log.Fatalf("RMQ Configuration not found @ %s: %v", config_path, err)
	}
	defer f.Close()

	var rmq_config config.RMQConfig
	decoder := yaml.NewDecoder(f)

	err = decoder.Decode(&rmq_config)
	if err != nil {
		log.Fatalf("Error decoding RMQ Config from %s: %v", config_path, err)
	}

	config_path = filepath.Join(*configDir, "inbound_rmq.yml")
	inboundFile, err := os.Open(config_path)
	if err != nil {
		log.Fatalf("Inbound RMQ Configuration not found @ %s: %v", config_path, err)
	}
	defer inboundFile.Close()

	var inboundConfig config.RMQInboundConfig
	inboundDecoder := yaml.NewDecoder(inboundFile)

	err = inboundDecoder.Decode(&inboundConfig)
	if err != nil {
		log.Fatalf("Error decoding Inbound RMQ Config from %s: %v", config_path, err)
	}

	config_path = filepath.Join(*configDir, "telemetry_node.yml")
	nf, err := os.Open(config_path)
	if err != nil {
		log.Fatalf("Node Configuration not found @ %s: %v", config_path, err)
	}
	defer nf.Close()

	var node_config config.RosNodeConfig
	nodeDecoder := yaml.NewDecoder(nf)

	err = nodeDecoder.Decode(&node_config)
	if err != nil {
		log.Fatalf("Error decoding Node Config from %s: %v", config_path, err)
	}

	log.Printf("Starting telemetry agent revision=%s agent_id=%q ros_master=%q", buildRevision(), node_config.AgentID, node_config.Address)

	config_path = filepath.Join(*configDir, "telemetry_topics.yml")
	topicsFile, err := os.Open(config_path)
	if err != nil {
		log.Fatalf("Telemetry topics configuration not found @ %s: %v", config_path, err)
	}
	defer topicsFile.Close()

	var topicsConfig config.TelemetryTopicsConfig
	topicsDecoder := yaml.NewDecoder(topicsFile)

	err = topicsDecoder.Decode(&topicsConfig)
	if err != nil {
		log.Fatalf("Error decoding telemetry topics config from %s: %v", config_path, err)
	}

	if len(topicsConfig.Topics) == 0 {
		log.Fatalf("No telemetry topics configured in %s", config_path)
	}

	err = channel.Supervise(ctx, node_config, rmq_config, topicsConfig.Topics, inboundConfig, &genState)
	if err != nil {
		log.Fatalf("Conductor Failed: %v", err)
	}
}
