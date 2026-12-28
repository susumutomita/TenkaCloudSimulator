CREATE TABLE IF NOT EXISTS aws_kms_aliases (
 region TEXT NOT NULL,name TEXT NOT NULL,key_id TEXT NOT NULL,target_created REAL NOT NULL,
 created REAL NOT NULL,updated REAL NOT NULL,PRIMARY KEY(region,name),
 FOREIGN KEY(region,key_id) REFERENCES aws_kms_keys(region,key_id) ON DELETE RESTRICT);
 CREATE TABLE IF NOT EXISTS aws_kms_alias_state (
 region TEXT PRIMARY KEY,revision INTEGER NOT NULL CHECK(typeof(revision)='integer' AND revision>=0),
 secret BLOB NOT NULL CHECK(typeof(secret)='blob' AND length(secret)=32));
