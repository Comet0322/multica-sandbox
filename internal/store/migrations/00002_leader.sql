-- +goose Up
-- The one leadership over the dispatch record. generation is the term: every
-- acquisition bumps it, and every write of the record checks it.
CREATE TABLE leader (
    name       text PRIMARY KEY,
    holder     text NOT NULL DEFAULT '',
    generation bigint NOT NULL DEFAULT 0,
    expires_at timestamptz NOT NULL DEFAULT '-infinity'
);
INSERT INTO leader (name) VALUES ('manager');

-- +goose Down
DROP TABLE leader;
