package tests

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hesampakdaman/inventory-service/internal/core/commands"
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

	// Act
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, buyers)

	for i := range buyers {
		wg.Go(func() {
			<-start // everyone waits here
			errs[i] = fx.Bus.Handle(t.Context(), &commands.ReserveProduct{
				ProductID: productID,
				RequestID: models.RequestID(uuid.New()),
				Qty:       1,
			})
		})
	}

	close(start)
	wg.Wait()

	// Assert
	var reserved int
	for _, err := range errs {
		if err == nil {
			reserved++
			continue
		}
		assert.ErrorIs(t, err, models.ErrInsufficientStock)
	}
	assert.Equal(t, 1, reserved)

	var rows int
	err := fx.Session.Query(
		`SELECT COUNT(reservation_id) FROM inventory WHERE product_id = ?`,
		productID.String(),
	).Scan(&rows)
	require.NoError(t, err)
	assert.Equal(t, 1, rows)
}
