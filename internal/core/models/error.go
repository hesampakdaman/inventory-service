package models

import "errors"

var (
	ErrConflict                = errors.New("product was changed by someone else")
	ErrInsufficientStock       = errors.New("insufficient stock")
	ErrInvalidReservationState = errors.New("reservation not pending")
	ErrProductNotFound         = errors.New("product not found")
	ErrReservationNotFound     = errors.New("reservation not found")
)
