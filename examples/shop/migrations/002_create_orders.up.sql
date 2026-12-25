CREATE TABLE orders (
    id         INTEGER PRIMARY KEY,
    product_id INTEGER NOT NULL REFERENCES products (id),
    quantity   INTEGER NOT NULL CHECK (quantity > 0)
);

-- The semicolons in the body do not end the statement.
CREATE TRIGGER take_from_stock AFTER INSERT ON orders
BEGIN
    UPDATE products SET stock = stock - NEW.quantity WHERE id = NEW.product_id;
    SELECT CASE WHEN stock < 0 THEN RAISE(ABORT, 'out of stock') END
      FROM products WHERE id = NEW.product_id;
END;
