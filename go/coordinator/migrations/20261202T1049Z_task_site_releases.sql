CREATE TABLE task_site_release (
    task_id text NOT NULL REFERENCES task(id) ON DELETE CASCADE,
    project_id text NOT NULL,
    pr_number bigint NOT NULL,
    pr_url text NOT NULL,
    merge_sha text NOT NULL,
    head_sha text NOT NULL,
    release_tag text NOT NULL,
    release_target text NOT NULL,
    PRIMARY KEY (task_id, pr_number, merge_sha, release_tag, release_target)
);

LOCK TABLE task_delivery_result IN SHARE ROW EXCLUSIVE MODE;

INSERT INTO task_site_release(task_id, project_id, pr_number, pr_url, merge_sha, head_sha, release_tag, release_target)
SELECT task_id, project_id, (proof->>'number')::bigint, proof->>'url', proof->>'mergeSha',
       proof->>'headSha', proof->>'release', proof->>'releaseTarget'
FROM task_delivery_result
WHERE project_id IS NOT NULL AND lower(proof->>'repo') = 'taskqorg/fleet'
  AND proof->>'delivered' = 'true' AND proof->>'releaseCovered' = 'true'
  AND pg_input_is_valid(proof->>'number', 'bigint')
  AND proof->>'mergeSha' ~ '^[[:xdigit:]]{40}$' AND proof->>'headSha' ~ '^[[:xdigit:]]{40}$'
  AND proof->>'releaseTarget' ~ '^[[:xdigit:]]{40}$'
  AND proof->>'url' <> '' AND proof->>'release' <> '';
