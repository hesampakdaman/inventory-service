package tests

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/hesampakdaman/inventory-service/internal/adapters/kafka"
	"github.com/hesampakdaman/inventory-service/internal/core/commands"
	"github.com/hesampakdaman/inventory-service/internal/core/messagebus"
	"github.com/hesampakdaman/inventory-service/internal/core/models"
)

// readRecords returns the first n records of a topic, without joining a group.
func readRecords(t *testing.T, topic string, n int) []*kgo.Record {
	t.Helper()

	client := must(kgo.NewClient(
		kgo.SeedBrokers(kafkaCluster.brokers...),
		kgo.ConsumeTopics(topic),
	))
	defer client.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	var recs []*kgo.Record
	for len(recs) < n {
		fetches := client.PollFetches(ctx)
		require.NoError(t, ctx.Err(), "got %d of %d records from %s", len(recs), n, topic)
		recs = append(recs, fetches.Records()...)
	}
	return recs
}

func headers(rec *kgo.Record) map[string]string {
	m := make(map[string]string)
	for _, h := range rec.Headers {
		m[h.Key] = string(h.Value)
	}
	return m
}

func newCreateProduct() commands.CreateProduct {
	return commands.CreateProduct{
		ProductID: models.ProductID(uuid.New()),
		RequestID: models.RequestID(uuid.New()),
		Title:     "title",
		Qty:       1,
	}
}

// A record that can't be decoded and one whose handler always fails both end up
// in the dead-letter topic, and the good record behind them is still handled.
func TestPoisonRecordsAreDeadLettered(t *testing.T) {
	// Arrange
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	client, topic := kafkaCluster.NewTopicClient(t)
	t.Cleanup(client.Close)
	dlq := topic + kafka.DeadLetterSuffix
	require.NoError(t, kafkaCluster.createTopic(t.Context(), dlq))

	poison, good := newCreateProduct(), newCreateProduct()

	poisonAttempts := 0 // only used by the consumer goroutine until handled is sent
	handled := make(chan commands.CreateProduct, 1)
	producer := kafka.NewProducerWithTopic(logger, client, kafka.Topic(topic))
	bus := messagebus.New(producer)
	messagebus.Register(bus, func(_ context.Context, cmd *commands.CreateProduct) error {
		if cmd.ProductID == poison.ProductID {
			poisonAttempts++
			return errors.New("always fails")
		}
		handled <- *cmd
		return nil
	})

	garbage := &kgo.Record{Topic: topic, Key: []byte("key"), Value: []byte("not json")}
	require.NoError(t, client.ProduceSync(t.Context(), garbage).FirstErr())
	require.NoError(t, producer.Publish(t.Context(), poison.ProductID.UUID(), poison))
	require.NoError(t, producer.Publish(t.Context(), good.ProductID.UUID(), good))

	// Act
	consumer := kafka.NewConsumer(logger, bus, client)
	consumer.RetryFor = 200 * time.Millisecond
	go consumer.Consume(t.Context())

	// Assert
	select {
	case got := <-handled:
		assert.Equal(t, good, got)
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the good command")
	}
	assert.Greater(t, poisonAttempts, 1, "a failing handler is retried first")

	original := readRecords(t, topic, 3)
	dead := readRecords(t, dlq, 2)
	require.Len(t, dead, 2)
	for i, wantErr := range []string{"decode failed", "always fails"} {
		assert.Equal(t, original[i].Key, dead[i].Key)
		assert.Equal(t, original[i].Value, dead[i].Value)
		assert.Contains(t, headers(dead[i])["error"], wantErr)
	}
	assert.Equal(t, "0", headers(dead[0])["offset"])
	assert.Equal(t, "1", headers(dead[1])["offset"])
}

// While the dead-letter topic is missing, the record must not be skipped: the
// consumer keeps trying, and dead-letters it once the topic exists.
func TestRecordIsKeptUntilDeadLetterSucceeds(t *testing.T) {
	// Arrange
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	setup, topic := kafkaCluster.NewTopicClient(t)
	setup.Close() // only needed for its topic
	client := kafkaCluster.NewClient(topic,
		kgo.UnknownTopicRetries(0), // fail fast when the topic is missing
		kgo.MetadataMinAge(100*time.Millisecond),
	)
	t.Cleanup(client.Close)

	attempts := make(chan struct{}, 100)
	producer := kafka.NewProducerWithTopic(logger, client, kafka.Topic(topic))
	bus := messagebus.New(producer)
	messagebus.Register(bus, func(context.Context, *commands.CreateProduct) error {
		select {
		case attempts <- struct{}{}:
		default:
		}
		return errors.New("always fails")
	})

	poison := newCreateProduct()
	require.NoError(t, producer.Publish(t.Context(), poison.ProductID.UUID(), poison))

	// Act
	consumer := kafka.NewConsumer(logger, bus, client)
	consumer.RetryFor = 0 // dead-letter after the first failure
	go consumer.Consume(t.Context())

	// Assert: a second attempt means the dead-letter publish failed and the record was kept
	for range 2 {
		select {
		case <-attempts:
		case <-time.After(20 * time.Second):
			t.Fatal("timed out waiting for the record to be tried again")
		}
	}

	dlq := topic + kafka.DeadLetterSuffix
	require.NoError(t, kafkaCluster.createTopic(t.Context(), dlq))
	key, err := poison.ProductID.UUID().MarshalBinary()
	require.NoError(t, err)
	assert.Equal(t, key, readRecords(t, dlq, 1)[0].Key)
}
