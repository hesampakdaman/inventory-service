package kafka

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/hesampakdaman/inventory-service/internal/core/messagebus"
)

type Consumer struct {
	logger *slog.Logger
	bus    *messagebus.Bus
	client *kgo.Client
}

func NewConsumer(logger *slog.Logger, bus *messagebus.Bus, client *kgo.Client) *Consumer {
	logger = logger.With("component", "Consumer")
	return &Consumer{
		logger: logger,
		bus:    bus,
		client: client,
	}
}

func (c Consumer) Consume(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
			fetches := c.client.PollFetches(ctx)
			for _, rec := range fetches.Records() {
				msg, err := Decode(rec.Value)
				if err != nil {
					c.logger.Error("decode failed", slog.Any("err", err))
					continue
				}

				if err := c.bus.Handle(ctx, msg); err != nil {
					if errors.Is(err, messagebus.ErrNoHandler) {
						c.logger.Debug(
							"no handler, skipping",
							slog.String("type", fmt.Sprintf("%T", msg)),
						)
						continue
					}
					c.logger.Error("handler failed", slog.Any("err", err))
					continue
				}
			}
		}
	}
}
