CREATE INDEX execution_native_spawn_first_failure ON execution
  ((coalesce(project_id, '')), (data->>'launchTriggerId'), host_id, (data->'nativeSpawnObservation'->>'generation'))
  WHERE data->'nativeSpawnObservation'->>'decision' = 'first_failure';
