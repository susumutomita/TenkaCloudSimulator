CREATE TABLE aws_ce_observations (
	observed INTEGER PRIMARY KEY,
	rate INTEGER NOT NULL CHECK(rate BETWEEN 1 AND 1000000),
	buckets TEXT NOT NULL CHECK(length(buckets) <= 1048576));
