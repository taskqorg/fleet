-- P-4742: a checkout defect now names its project in its cause. An open one keeps its row under the new cause, so no start
-- of another project closes it and no second Problem opens beside it.
SELECT migration_save_changes('problem');
UPDATE problem SET cause = regexp_replace(cause, ':(host_review_checkout|host_roots)$', ':project:' || project_id || ':\1')
WHERE state = 'open' AND source = 'placement-defect' AND project_id IS NOT NULL
  AND cause ~ '^placement-defect:host:[^:]+:(host_review_checkout|host_roots)$';
