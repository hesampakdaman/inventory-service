package repository

import (
	"context"
	"errors"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"github.com/hesampakdaman/inventory-service/internal/core/models"
)

type Writer struct {
	session *gocql.Session
}

func NewWriterRepository(sess *gocql.Session) Writer {
	return Writer{
		session: sess,
	}
}

func (w Writer) Get(ctx context.Context, id models.ProductID) (models.Product, error) {
	p := models.Product{
		ID:  id,
		Res: map[models.ReservationID]models.Reservation{},
	}
	if err := w.session.Query(`
        SELECT available, reserved, version FROM inventory
        WHERE product_id = ? LIMIT 1;`,
		id.String(),
	).ScanContext(ctx, &p.Available, &p.Reserved, &p.Version); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return models.Product{}, models.ErrProductNotFound
		}
		return models.Product{}, err
	}
	return p, nil
}

func (w Writer) GetWithReservation(
	ctx context.Context,
	productID models.ProductID,
	reservationID models.ReservationID,
) (models.Product, error) {
	product, err := w.Get(ctx, productID)
	if err != nil {
		return models.Product{}, err
	}

	r := models.Reservation{ID: reservationID, ProductID: productID}
	if err := w.session.Query(`
        SELECT qty, state FROM inventory
        WHERE product_id = ? AND reservation_id = ?;`,
		productID.String(), reservationID.String(),
	).ScanContext(ctx, &r.Qty, &r.State); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return product, nil // no reservation yet
		}
		return models.Product{}, err
	}
	product.Res[reservationID] = r

	return product, nil
}

// Create stores a new product's stock at version 1, unless it already exists,
// and then its title and description. A retry after a crash between the two
// writes completes the second one without touching the stock.
func (w Writer) Create(ctx context.Context, p models.Product) error {
	if _, err := w.session.Query(`
        INSERT INTO inventory (product_id, available, reserved, version)
        VALUES (?, ?, ?, 1)
        IF NOT EXISTS;`,
		p.ID.String(), p.Available, p.Reserved,
	).MapScanCASContext(ctx, map[string]any{}); err != nil {
		return err
	}

	return w.session.Query(`
        INSERT INTO products (product_id, title, description)
        VALUES (?, ?, ?);`,
		p.ID.String(), p.Title, p.Description,
	).ExecContext(ctx)
}

// Save writes the product's stock and reservations in one conditional batch.
// It applies only if the stored version still equals p.Version, the version
// that was read; otherwise it returns models.ErrConflict.
func (w Writer) Save(ctx context.Context, p models.Product) error {
	batch := w.session.Batch(gocql.LoggedBatch)

	batch.Query(`
        UPDATE inventory SET available = ?, reserved = ?, version = ?
        WHERE product_id = ?
        IF version = ?;`,
		p.Available, p.Reserved, p.Version+1, p.ID.String(), p.Version,
	)
	for _, r := range p.Reservations() {
		batch.Query(`
        INSERT INTO inventory (product_id, reservation_id, qty, state)
        VALUES (?, ?, ?, ?);`,
			p.ID.String(), r.ID.String(), r.Qty, r.State,
		)
	}

	applied, iter, err := batch.MapExecCASContext(ctx, map[string]any{})
	if iter != nil {
		if cerr := iter.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		return err
	}
	if !applied {
		return models.ErrConflict
	}

	return nil
}
