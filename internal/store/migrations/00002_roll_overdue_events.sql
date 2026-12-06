-- +goose Up
-- A calendar event for a missed chore stays on the day it was due, in the
-- past where nobody looks. With this on, an open overdue chore is shown on
-- today instead, until somebody completes, skips, or snoozes it.
ALTER TABLE households
    ADD COLUMN roll_overdue_events boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE households DROP COLUMN roll_overdue_events;
