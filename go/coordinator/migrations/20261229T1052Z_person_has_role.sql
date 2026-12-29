-- Every person has a role. The code that writes this table already refuses an empty list; now the table does too.
ALTER TABLE person ADD CONSTRAINT person_has_role CHECK (cardinality(roles) > 0);
