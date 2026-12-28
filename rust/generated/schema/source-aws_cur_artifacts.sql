CREATE TABLE IF NOT EXISTS aws_cur_artifacts(
	bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE CASCADE,
	key TEXT NOT NULL,definition_seq INTEGER NOT NULL,
	version_seq INTEGER NOT NULL REFERENCES aws_s3_versions(seq) ON DELETE CASCADE,
	PRIMARY KEY(bucket,key,version_seq));
