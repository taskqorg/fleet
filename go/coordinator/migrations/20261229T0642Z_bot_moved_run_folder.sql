-- Migration 117 moved nine Codex runs of one bot from its home conversation (1e289036) to six new ones. Their threads
-- live in the folder of the old conversation on pds18 and do not resume in another. The runs now name that folder as their
-- working directory, so the usual comparison of directories at dispatch (checkBotDispatchCompatibility) sees the change and
-- hands the history over. The query that looked for such runs in every conversation at every bot turn goes.
SELECT migration_save_changes('execution');
UPDATE execution
SET data['dispatch']['workingDirectory'] = '"/home/fleet-agent/data/executor-pds18/sessions/1e289036-e602-41b7-a0c4-70eb9412bb3a/worktree"'::jsonb
WHERE id IN ('93206910-37b8-403b-9028-2ecfbdea14de', '935d3519-1344-4cfe-abd7-bfd16933bc7a', 'af63048a-23a6-415f-8ba3-aac2329c28cb',
 'd92c5848-3434-47a0-8a87-db80765c858c', '3e36f254-291a-4c87-a138-6ffa9a27c1c1', 'bdbd08ea-ba76-443d-a044-e48c5c2561e6',
 'efb52c5c-ed06-4d25-8f5d-1c008f2fe727', 'c0c373c2-8619-44be-9d61-21edb3b37c44', '54c675d4-d4cb-4aff-9b60-93d020425407');
