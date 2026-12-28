CREATE TABLE gcp_telco_projects(
 project TEXT PRIMARY KEY, number TEXT NOT NULL UNIQUE, owner TEXT NOT NULL);
CREATE TABLE gcp_telco_blueprints(
 name TEXT PRIMARY KEY, parent TEXT NOT NULL, doc BLOB NOT NULL);
CREATE INDEX gcp_telco_parent ON gcp_telco_blueprints(parent,name);
CREATE TABLE gcp_telco_revisions(
 blueprint TEXT NOT NULL REFERENCES gcp_telco_blueprints(name) ON DELETE CASCADE,
 revision INTEGER NOT NULL, doc BLOB NOT NULL, PRIMARY KEY(blueprint,revision));
