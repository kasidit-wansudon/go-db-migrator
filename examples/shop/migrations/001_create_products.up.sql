CREATE TABLE products (
    id    INTEGER PRIMARY KEY,
    name  TEXT    NOT NULL,
    stock INTEGER NOT NULL DEFAULT 0
);

INSERT INTO products (name, stock) VALUES ('Coffee; ground', 12), ('Tea', 30);
