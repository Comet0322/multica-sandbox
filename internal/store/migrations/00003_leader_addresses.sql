-- +goose Up
-- Where the leader is reached, by listener (pods, admin): written with each
-- acquisition, so a follower forwards what it is asked to the leader.
ALTER TABLE leader ADD COLUMN addresses jsonb NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE leader DROP COLUMN addresses;
