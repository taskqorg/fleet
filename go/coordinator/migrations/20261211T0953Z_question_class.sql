ALTER TABLE question ADD COLUMN class text NOT NULL DEFAULT 'information'
  CHECK (class IN ('owner_action', 'owner_decision', 'information'));

UPDATE question
SET class = CASE
  WHEN kind = 'secret'
    OR data ?| ARRAY['access', 'approval', 'budgetAsk', 'siteAccessKeys', 'ownerActionReason']
    OR data->>'blocker' IN ('access', 'authority')
    OR data->>'escalation' IN ('only-you', 'authority') THEN 'owner_action'
  ELSE 'owner_decision'
END
WHERE kind <> 'acceptance' AND data->>'blocker' IS DISTINCT FROM 'technical'
  AND NOT (data ?| ARRAY['taskRecovery', 'notice', 'rule', 'cause'])
  AND NOT (data @> '{"idle":true}'::jsonb)
  AND (kind = 'secret'
    OR data ?| ARRAY['access', 'approval', 'budgetAsk', 'siteAccessKeys', 'ownerActionReason',
      'productChoice', 'designOffer', 'designUnsealedSelection', 'deliveryAuthority', 'reviewConvergence']
    OR data->>'blocker' IN ('access', 'authority', 'product')
    OR data->>'escalation' IN ('only-you', 'authority', 'product'))
  AND NOT (text LIKE 'Waiting on you:%' OR text LIKE 'Critical problem % needs your attention.%');

ALTER TABLE task ADD COLUMN delivered_result jsonb;
ALTER TABLE task ADD COLUMN acceptance_evidence jsonb;
