package kafka

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"strconv"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/hesampakdaman/inventory-service/internal/core/messagebus"
)

const (
	baseRetryWait = 100 * time.Millisecond
	maxRetryWait  = 5 * time.Second

	defaultRetryFor = 3 * time.Minute

	// DeadLetterSuffix is added to a topic's name to get its dead-letter topic.
	DeadLetterSuffix = ".dlq"
)

var errDecode = errors.New("decode failed")

type Consumer struct {
	// RetryFor is how long a failing record is retried before it is
	// dead-lettered. It holds up its partition for that long.
	RetryFor time.Duration

	logger *slog.Logger
	bus    *messagebus.Bus
	client *kgo.Client
}

func NewConsumer(logger *slog.Logger, bus *messagebus.Bus, client *kgo.Client) *Consumer {
	logger = logger.With("component", "Consumer")
	return &Consumer{
		RetryFor: defaultRetryFor,
		logger:   logger,
		bus:      bus,
		client:   client,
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
				if err := c.process(ctx, rec); err != nil {
					return // shutting down: rec is not marked, so it comes back
				}
				c.client.MarkCommitRecords(rec)
			}
		}
	}
}

// process returns nil once rec is handled or dead-lettered. Until then it
// retries, so later records for the same product can't overtake it. It returns
// an error only if ctx is cancelled.
func (c Consumer) process(ctx context.Context, rec *kgo.Record) error {
	deadline := time.Now().Add(c.RetryFor)
	wait := baseRetryWait
	for attempt := 1; ; attempt++ {
		err := c.handle(ctx, rec)
		if err == nil {
			return nil
		}

		// Retrying can't fix a record we can't decode, so give up on it at once.
		if errors.Is(err, errDecode) || time.Now().After(deadline) {
			dlqErr := c.deadLetter(ctx, rec, err)
			if dlqErr == nil {
				return nil
			}
			err = errors.Join(err, dlqErr)
		}

		c.logger.Error("record failed, retrying",
			slog.Int("attempt", attempt),
			slog.Int64("offset", rec.Offset),
			slog.Any("err", err),
		)

		// Wait a random time between half of wait and all of it.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait/2 + rand.N(wait/2)):
		}
		wait = min(2*wait, maxRetryWait)
	}
}

// deadLetter copies rec to the dead-letter topic, with the reason and its
// origin as headers.
func (c Consumer) deadLetter(ctx context.Context, rec *kgo.Record, reason error) error {
	dead := &kgo.Record{
		Topic: rec.Topic + DeadLetterSuffix,
		Key:   rec.Key,
		Value: rec.Value,
		Headers: append(slices.Clone(rec.Headers),
			kgo.RecordHeader{Key: "error", Value: []byte(reason.Error())},
			kgo.RecordHeader{Key: "partition", Value: []byte(strconv.Itoa(int(rec.Partition)))},
			kgo.RecordHeader{Key: "offset", Value: []byte(strconv.FormatInt(rec.Offset, 10))},
		),
	}
	if err := c.client.ProduceSync(ctx, dead).FirstErr(); err != nil {
		return fmt.Errorf("dead-letter publish: %w", err)
	}

	c.logger.Error("record dead-lettered",
		slog.String("topic", dead.Topic),
		slog.Int("partition", int(rec.Partition)),
		slog.Int64("offset", rec.Offset),
		slog.Any("err", reason),
	)
	return nil
}

// handle returns nil when we are done with rec, which includes skipping a
// message that has no handler. A panic becomes an error.
func (c Consumer) handle(ctx context.Context, rec *kgo.Record) (err error) {
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("handler panicked",
				slog.Any("panic", r),
				slog.String("stack", string(debug.Stack())),
			)
			err = fmt.Errorf("panic: %v", r)
		}
	}()

	msg, err := Decode(rec.Value)
	if err != nil {
		return fmt.Errorf("%w: %w", errDecode, err)
	}

	err = c.bus.Handle(ctx, msg)
	if errors.Is(err, messagebus.ErrNoHandler) {
		c.logger.Debug("no handler, skipping", slog.String("type", fmt.Sprintf("%T", msg)))
		return nil
	}
	return err
}
