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

	"github.com/hesampakdaman/inventory-service/internal/adapters/kafka"
	"github.com/hesampakdaman/inventory-service/internal/adapters/repository"
	"github.com/hesampakdaman/inventory-service/internal/app"
	"github.com/hesampakdaman/inventory-service/internal/core/commands"
	"github.com/hesampakdaman/inventory-service/internal/core/events"
	"github.com/hesampakdaman/inventory-service/internal/core/messagebus"
	"github.com/hesampakdaman/inventory-service/internal/core/models"
	"github.com/hesampakdaman/inventory-service/internal/service"
)

type producerFunc func(ctx context.Context, key uuid.UUID, msg any) error

func (f producerFunc) Publish(ctx context.Context, key uuid.UUID, msg any) error {
	return f(ctx, key, msg)
}

// The first consumer handles one command and fails the next: it saves the
// product but can't publish the event. After a restart, only the failed command
// must come back.
func TestFailedCommandIsRedeliveredAfterRestart(t *testing.T) {
	// Arrange
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	session, err := cassandraDB.Session(t)
	require.NoError(t, err)
	t.Cleanup(session.Close)

	newCmd := func(title string) commands.CreateProduct {
		return commands.CreateProduct{
			ProductID: models.ProductID(uuid.New()),
			RequestID: models.RequestID(uuid.New()),
			Title:     title,
			Qty:       1,
		}
	}
	handled, failed := newCmd("handled"), newCmd("failed")

	client1, topic := kafkaCluster.NewTopicClient(t)
	t.Cleanup(client1.Close)

	publishFailed := make(chan struct{}, 1)
	bus1 := messagebus.New(producerFunc(func(_ context.Context, key uuid.UUID, _ any) error {
		if key != failed.ProductID.UUID() {
			return nil
		}
		select {
		case publishFailed <- struct{}{}:
		default:
		}
		return errors.New("broker unavailable")
	}))
	service.New(logger, bus1, repository.NewWriterRepository(session))

	producer := kafka.NewProducerWithTopic(logger, client1, kafka.Topic(topic))
	for _, cmd := range []commands.CreateProduct{handled, failed} {
		require.NoError(t, producer.Publish(t.Context(), cmd.ProductID.UUID(), cmd))
	}

	// Act: consume until the publish fails, then stop
	ctx1, stop := context.WithCancel(t.Context())
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		kafka.NewConsumer(logger, bus1, client1).Consume(ctx1)
	}()

	select {
	case <-publishFailed:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the publish to fail")
	}
	stop() // the consumer is still retrying the failed command
	<-stopped
	client1.Close() // commits what was marked

	// Act: restart with a working producer
	client2 := kafkaCluster.NewClient(topic)
	t.Cleanup(client2.Close)
	app2 := app.New(logger, session, client2, kafka.Topic(topic))
	received := make(chan *events.ProductCreated, 2)
	messagebus.Register(app2.Bus, func(_ context.Context, e *events.ProductCreated) error {
		received <- e
		return nil
	})
	go app2.Consumer.Consume(t.Context())

	// Assert: records keep their order, so a redelivered "handled" would arrive first
	select {
	case got := <-received:
		assert.Equal(t, &events.ProductCreated{
			ProductID: failed.ProductID,
			RequestID: failed.RequestID,
			Title:     failed.Title,
			Available: failed.Qty,
		}, got)
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for ProductCreated")
	}
}

// Publishing ProductCreated fails, then panics, then works. The consumer must
// retry in place: the event is published, and the reservation that follows for
// the same product waits its turn.
func TestFailedCommandIsRetriedInOrder(t *testing.T) {
	// Arrange
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	session, err := cassandraDB.Session(t)
	require.NoError(t, err)
	t.Cleanup(session.Close)

	client, topic := kafkaCluster.NewTopicClient(t)
	t.Cleanup(client.Close)
	producer := kafka.NewProducerWithTopic(logger, client, kafka.Topic(topic))

	attempts := 0 // only used by the consumer goroutine
	bus := messagebus.New(producerFunc(func(ctx context.Context, key uuid.UUID, msg any) error {
		if _, ok := msg.(events.ProductCreated); ok {
			attempts++
			switch attempts {
			case 1:
				return errors.New("broker unavailable")
			case 2:
				panic("bug in producer")
			}
		}
		return producer.Publish(ctx, key, msg)
	}))
	service.New(logger, bus, repository.NewWriterRepository(session))

	received := make(chan any, 2)
	messagebus.Register(bus, func(_ context.Context, e *events.ProductCreated) error {
		received <- e
		return nil
	})
	messagebus.Register(bus, func(_ context.Context, e *events.ReservationCreated) error {
		received <- e
		return nil
	})

	create := commands.CreateProduct{
		ProductID: models.ProductID(uuid.New()),
		RequestID: models.RequestID(uuid.New()),
		Title:     "title",
		Qty:       1,
	}
	reserve := commands.ReserveProduct{
		ProductID: create.ProductID,
		RequestID: models.RequestID(uuid.New()),
		Qty:       1,
	}

	// Act
	key := create.ProductID.UUID()
	require.NoError(t, producer.Publish(t.Context(), key, create))
	require.NoError(t, producer.Publish(t.Context(), key, reserve))
	go kafka.NewConsumer(logger, bus, client).Consume(t.Context())

	// Assert
	expected := []any{
		&events.ProductCreated{
			ProductID: create.ProductID,
			RequestID: create.RequestID,
			Title:     create.Title,
			Available: create.Qty,
		},
		&events.ReservationCreated{
			ReservationID: models.NewReservationID(reserve.ProductID, reserve.RequestID),
			ProductID:     reserve.ProductID,
			RequestID:     reserve.RequestID,
			Qty:           reserve.Qty,
		},
	}
	for _, want := range expected {
		select {
		case got := <-received:
			assert.Equal(t, want, got)
		case <-time.After(20 * time.Second):
			t.Fatalf("timed out waiting for %T", want)
		}
	}
}
