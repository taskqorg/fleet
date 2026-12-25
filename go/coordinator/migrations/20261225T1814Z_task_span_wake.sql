-- The task chain (docs/designs/fleet-telemetry.md §1, Task chain): fleet_task_span hands each ended state and wait of a
-- task to the coordinator through the wake outbox, which takes one more channel.
ALTER TABLE wake_outbox DROP CONSTRAINT wake_outbox_channel_check;
ALTER TABLE wake_outbox ADD CONSTRAINT wake_outbox_channel_check CHECK (channel IN ('fleet_change','fleet_work','fleet_resource_summary','fleet_task_span'));
