package service

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/hesampakdaman/inventory-service/internal/core/commands"
	"github.com/hesampakdaman/inventory-service/internal/core/events"
	"github.com/hesampakdaman/inventory-service/internal/core/models"
)

const (
	maxReserveAttempts = 10
	baseBackoff        = 5 * time.Millisecond
	maxBackoff         = 200 * time.Millisecond
)

func (s Service) Reserve(ctx context.Context, cmd *commands.ReserveProduct) error {
	resID := models.NewReservationID(cmd.ProductID, cmd.RequestID)

	log := s.logger.With(
		slog.String("product_id", cmd.ProductID.String()),
		slog.String("reservation_id", resID.String()),
		slog.String("request_id", cmd.RequestID.String()),
		slog.Int("quantity", cmd.Qty),
	)

	log.DebugContext(ctx, "Starting reservation flow.")

	var (
		res      models.Reservation
		err      error
		attempts int
	)
	for attempts = 1; ; attempts++ {
		res, err = s.tryReserve(ctx, cmd, resID)
		if !errors.Is(err, models.ErrConflict) || attempts == maxReserveAttempts {
			break
		}
		wait := backoff(attempts)
		log.DebugContext(
			ctx,
			"Version conflict, retrying.",
			slog.Int("attempt", attempts),
			slog.Duration("backoff", wait),
		)
		if err := sleep(ctx, wait); err != nil {
			return err
		}
	}
	log = log.With(slog.Int("attempts", attempts))

	if err != nil {
		reason, ok := failureReason(err)
		if !ok {
			// A fault such as Cassandra being down: return it so the command is retried.
			log.ErrorContext(ctx, "Reservation failed.", slog.String("error", err.Error()))
			return err
		}

		log.InfoContext(ctx, "Reservation rejected.", slog.String("reason", reason))
		if err := s.bus.Publish(ctx, cmd.ProductID.UUID(), events.ReservationFailed{
			ReservationID: resID,
			ProductID:     cmd.ProductID,
			RequestID:     cmd.RequestID,
			Reason:        reason,
		}); err != nil {
			log.ErrorContext(
				ctx,
				"Failed to publish ReservationFailed event.",
				slog.String("error", err.Error()),
			)
			return err // not reported yet: retry
		}
		return nil // reported; a retry would only repeat it
	}

	// One publish, whether we just reserved or the reservation already existed.
	if err := s.bus.Publish(ctx, cmd.ProductID.UUID(), events.ReservationCreated{
		ReservationID: resID,
		ProductID:     cmd.ProductID,
		RequestID:     cmd.RequestID,
		Qty:           res.Qty,
	}); err != nil {
		log.ErrorContext(
			ctx,
			"Failed to publish ReservationCreated event.",
			slog.String("error", err.Error()),
		)
		return err
	}

	log.DebugContext(ctx, "Reservation successfully completed.")
	return nil
}

// tryReserve is one read, check, write round. models.ErrConflict means the
// product changed after we read it: read again and retry.
func (s Service) tryReserve(
	ctx context.Context,
	cmd *commands.ReserveProduct,
	resID models.ReservationID,
) (models.Reservation, error) {
	product, err := s.repo.GetWithReservation(ctx, cmd.ProductID, resID)
	if err != nil {
		return models.Reservation{}, err
	}

	if r, err := product.Reservation(resID); err == nil {
		return r, nil // already reserved, by an earlier attempt or a duplicate
	}

	if err := product.Reserve(cmd.Qty, resID); err != nil {
		return models.Reservation{}, err
	}

	if err := s.repo.Save(ctx, product); err != nil {
		return models.Reservation{}, err
	}

	return product.Res[resID], nil
}

// failureReason maps an error that rejects the request to its reason. ok is
// false for faults, such as Cassandra being unreachable, that a retry may fix.
func failureReason(err error) (reason string, ok bool) {
	switch {
	case errors.Is(err, models.ErrInsufficientStock):
		return events.ReasonInsufficientStock, true
	case errors.Is(err, models.ErrProductNotFound):
		return events.ReasonProductNotFound, true
	case errors.Is(err, models.ErrConflict):
		return events.ReasonConflict, true
	default:
		return "", false
	}
}

// backoff picks a random wait between 0 and baseBackoff·2^(attempt-1), capped
// at maxBackoff. The randomness spreads out buyers that conflicted together.
func backoff(attempt int) time.Duration {
	return rand.N(min(baseBackoff<<(attempt-1), maxBackoff))
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
