package iface

import (
	"context"
	"go_agent/config"
)

type Builder interface {
	RunPipeline(context.Context, config.RRPipelineConfig) error
}
