CREATE TABLE store_object_observation (
    store_id text PRIMARY KEY REFERENCES store(id) ON DELETE CASCADE,
    observed_at timestamptz NOT NULL
);

CREATE VIEW store_freshness WITH (security_invoker = true) AS
SELECT s.id AS store_id, greatest(s.observed_at, o.observed_at) AS observed_at
FROM store s LEFT JOIN store_object_observation o ON o.store_id = s.id;
