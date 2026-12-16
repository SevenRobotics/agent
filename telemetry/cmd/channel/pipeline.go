package channel

import (
	"context"
	"fmt"
	"go_agent/config"
	"go_agent/publishers/rmq"
	"go_agent/subscribers"
	"log"
)

func runPipeline[S, P any](ctx context.Context, conf config.RRPipelineConfig, convert func(S) (P, error), serialize func(P) ([]byte, error)) error {
	session, err := rmq.Open(ctx, conf.RMQConnConfig)
	if err != nil {
		return err
	}
	defer session.Close()
	conf.RMQPubConfig.Ctx = ctx
	publisher, err := rmq.NewRMQPublisher[P](conf.RMQPubConfig, session)
	if err != nil {
		return err
	}
	publisher.SetSerializer(serialize)
	samples := make(chan S)
	sub := subscribers.NewRosSubscriber[S](conf.SubConfig, nil)
	defer sub.Close()
	if err := sub.Initialise(samples); err != nil {
		return err
	}
	log.Printf("Outbound pipeline ready topic=%q", conf.SubConfig.Topic)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-session.Closed:
			return fmt.Errorf("RabbitMQ channel closed: %v", err)
		case sample := <-samples:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			msg, err := convert(sample)
			if err != nil {
				return fmt.Errorf("convert: %w", err)
			}
			if err := publisher.Send(msg); err != nil {
				return fmt.Errorf("publish: %w", err)
			}
		}
	}
}
