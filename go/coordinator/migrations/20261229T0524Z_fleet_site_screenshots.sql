-- The right to capture, store and read pictures of Fleet's own site moves from the code to the setting of project fleet
-- (docs/contracts/managed-browser.md): exactly the policy that the code held, no other project, and never over a stored
-- agentSiteAccess. The text stays canonical (canonicalText): agentSiteAccess is the first key of these settings.
SELECT migration_save_changes('definition');
INSERT INTO definition_revision(kind, id, revision, parent, content, content_sha, repo_base, source, actor_kind, message)
SELECT kind, id, head + 1, head, content, encode(sha256(convert_to(content, 'UTF8')), 'hex'), repo_sha, 'editor', 'system',
 'Screenshot policy of the built-in site moved from the code'
FROM (SELECT d.kind, d.id, d.head, d.repo_sha, replace(r.content, E'\n  "settings": {\n', E'\n  "settings": {
    "agentSiteAccess": {
      "mode": "web",
      "screenshots": {
        "capture": true,
        "read": "full-access",
        "storage": "task",
        "targetId": "web"
      }
    },\n') AS content
  FROM definition d JOIN definition_revision r ON r.kind = d.kind AND r.id = d.id AND r.revision = d.head
  WHERE d.kind = 'project' AND d.id = 'fleet' AND d.retired_at IS NULL
   AND r.content::jsonb->'settings'->'agentSiteAccess' IS NULL) moved;
UPDATE definition d SET head = r.revision
FROM definition_revision r
WHERE d.kind = 'project' AND d.id = 'fleet' AND r.kind = d.kind AND r.id = d.id AND r.revision = d.head + 1
 AND r.message = 'Screenshot policy of the built-in site moved from the code';
