-- Read archived observations by observation hour even if the execution ended earlier.
CREATE INDEX usage_observation_hour_at ON usage_observation_hour (hour, execution_id);
