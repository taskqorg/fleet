CREATE TABLE person_group (
    id text PRIMARY KEY,
    name text NOT NULL
);
CREATE UNIQUE INDEX person_group_name ON person_group (lower(name));

CREATE TABLE person_group_member (
    group_id text NOT NULL REFERENCES person_group(id) ON DELETE CASCADE,
    email text NOT NULL REFERENCES person(email) ON DELETE CASCADE,
    PRIMARY KEY (group_id, email)
);
CREATE INDEX person_group_member_email ON person_group_member (email);

CREATE TABLE project_person_group (
    project_id text NOT NULL,
    group_id text NOT NULL REFERENCES person_group(id),
    PRIMARY KEY (project_id, group_id)
);
CREATE INDEX project_person_group_group ON project_person_group (group_id);
