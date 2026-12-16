package channel

import (
	"context"
	"go_agent/config"
)

type BuilderUtil[S any, P any] struct {
	MsgConverter func(in S) (P, error)
	Serializer   func(msg P) ([]byte, error)
}

func (b *BuilderUtil[S, P]) RunPipeline(ctx context.Context, conf config.RRPipelineConfig) error {
	return runPipeline(ctx, conf, b.MsgConverter, b.Serializer)
}
