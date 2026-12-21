package tests

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hesampakdaman/inventory-service/internal/core/commands"
	"github.com/hesampakdaman/inventory-service/internal/core/events"
	"github.com/hesampakdaman/inventory-service/internal/core/messagebus"
	"github.com/hesampakdaman/inventory-service/internal/core/models"
)

func TestReserveDoesNotOversell(t *testing.T) {
	t.Parallel()

	// Arrange
	const buyers = 50
	fx := NewFixture(t)
	productID := models.ProductID(uuid.New())
	require.NoError(t, fx.Bus.Publish(t.Context(), productID.UUID(), commands.CreateProduct{
		ProductID:   productID,
		RequestID:   models.RequestID(uuid.New()),
		Title:       "title",
		Description: "description",
		Qty:         1,
	}))
	require.Eventually(t, func() bool {
		_, err := fx.App.Repo.Get(t.Context(), productID)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)

	var (
		mu      sync.Mutex
		created []events.ReservationCreated
		failed  []events.ReservationFailed
	)
	_ = messagebus.Register(fx.Bus, func(_ context.Context, e *events.ReservationCreated) error {
		mu.Lock()
		defer mu.Unlock()
		created = append(created, *e)
		return nil
	})
	_ = messagebus.Register(fx.Bus, func(_ context.Context, e *events.ReservationFailed) error {
		mu.Lock()
		defer mu.Unlock()
		failed = append(failed, *e)
		return nil
	})

	// Act
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, buyers)
	requestIDs := make([]models.RequestID, buyers)

	for i := range buyers {
		requestIDs[i] = models.RequestID(uuid.New())
		wg.Go(func() {
			<-start // everyone waits here
			errs[i] = fx.Bus.Handle(t.Context(), &commands.ReserveProduct{
				ProductID: productID,
				RequestID: requestIDs[i],
				Qty:       1,
			})
		})
	}

	close(start)
	wg.Wait()

	// Assert
	for _, err := range errs {
		require.NoError(t, err) // a rejection is reported as an event, not an error
	}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(created)+len(failed) >= buyers
	}, 10*time.Second, 10*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()

	// Every buyer hears exactly one outcome: one winner, the rest sold out.
	require.Len(t, created, 1)
	require.Len(t, failed, buyers-1)
	notified := []models.RequestID{created[0].RequestID}
	for _, e := range failed {
		notified = append(notified, e.RequestID)
		assert.Equal(t, productID, e.ProductID)
		assert.Equal(t, models.NewReservationID(productID, e.RequestID), e.ReservationID)
		assert.Equal(t, events.ReasonInsufficientStock, e.Reason)
	}
	assert.ElementsMatch(t, requestIDs, notified)

	var rows int
	err := fx.Session.Query(
		`SELECT COUNT(reservation_id) FROM inventory WHERE product_id = ?`,
		productID.String(),
	).Scan(&rows)
	require.NoError(t, err)
	assert.Equal(t, 1, rows)
}
