CREATE TABLE IF NOT EXISTS aws_catalog_owned_postgres(
 slot INTEGER PRIMARY KEY CHECK(slot=1), arn TEXT NOT NULL,
 seq INTEGER NOT NULL CHECK(seq>0), generation INTEGER NOT NULL CHECK(generation>0),
 owner TEXT NOT NULL);
CREATE TRIGGER IF NOT EXISTS aws_catalog_owned_postgres_update
BEFORE UPDATE ON aws_catalog_resources
WHEN OLD.service='rds' AND OLD.kind='dbInstance' AND EXISTS(
 SELECT 1 FROM aws_catalog_owned_postgres
 WHERE arn=OLD.arn AND seq=OLD.seq AND generation=OLD.generation)
BEGIN SELECT RAISE(ABORT,'owned PostgreSQL cleanup required'); END;
CREATE TRIGGER IF NOT EXISTS aws_catalog_owned_postgres_delete
BEFORE DELETE ON aws_catalog_resources
WHEN OLD.service='rds' AND OLD.kind='dbInstance' AND EXISTS(
 SELECT 1 FROM aws_catalog_owned_postgres
 WHERE arn=OLD.arn AND seq=OLD.seq AND generation=OLD.generation)
BEGIN SELECT RAISE(ABORT,'owned PostgreSQL cleanup required'); END;
