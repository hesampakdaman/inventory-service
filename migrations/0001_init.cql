CREATE TABLE IF NOT EXISTS products (
    product_id uuid PRIMARY KEY,
    title text,
    description text
);

CREATE TABLE IF NOT EXISTS inventory (
    product_id uuid,
    reservation_id uuid,
    available int static,
    reserved int static,
    version int static,
    qty int,
    state text,
    PRIMARY KEY (product_id, reservation_id)
);