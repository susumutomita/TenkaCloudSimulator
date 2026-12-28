CREATE TABLE IF NOT EXISTS aws_pipeline_notices(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, arn TEXT NOT NULL UNIQUE, region TEXT NOT NULL, name TEXT NOT NULL,
 pipeline TEXT NOT NULL, stack TEXT NOT NULL, resource TEXT NOT NULL, rule TEXT NOT NULL,
 UNIQUE(region,name), UNIQUE(stack,resource,pipeline));
