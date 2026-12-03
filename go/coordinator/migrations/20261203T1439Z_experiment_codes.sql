ALTER TABLE experiment ADD COLUMN code text UNIQUE;

UPDATE experiment SET code = fleet_issue_code('E', project_id, id) WHERE code IS NULL;
