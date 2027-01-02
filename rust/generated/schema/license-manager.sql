CREATE TABLE gcp_lm_projects(project TEXT PRIMARY KEY, number TEXT NOT NULL, owner TEXT NOT NULL, page_key BLOB NOT NULL);
CREATE TABLE gcp_lm_products(project TEXT NOT NULL REFERENCES gcp_lm_projects(project), product TEXT NOT NULL, PRIMARY KEY(project,product));
CREATE TABLE gcp_lm_configurations(name TEXT PRIMARY KEY, scope TEXT NOT NULL, product TEXT NOT NULL, month TEXT NOT NULL, doc BLOB NOT NULL, UNIQUE(scope,product));
CREATE TABLE gcp_lm_operations(name TEXT PRIMARY KEY, scope TEXT NOT NULL, target TEXT NOT NULL, verb TEXT NOT NULL, created TEXT NOT NULL, ended TEXT NOT NULL DEFAULT '', result BLOB NOT NULL);
CREATE TABLE gcp_lm_hidden_operations(name TEXT PRIMARY KEY REFERENCES gcp_lm_operations(name) ON DELETE CASCADE);
CREATE INDEX gcp_lm_scoped_operations ON gcp_lm_operations(scope,name);
CREATE TABLE gcp_lm_requests(scope TEXT NOT NULL, request_id TEXT NOT NULL, fingerprint TEXT NOT NULL, op TEXT NOT NULL, retain_until INTEGER NOT NULL, PRIMARY KEY(scope,request_id));
CREATE INDEX gcp_lm_request_operation ON gcp_lm_requests(op,retain_until);
CREATE INDEX gcp_lm_request_expiration ON gcp_lm_requests(scope,retain_until);
