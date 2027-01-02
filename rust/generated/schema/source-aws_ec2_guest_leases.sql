CREATE TABLE IF NOT EXISTS aws_ec2_guest_leases (
 account TEXT NOT NULL, region TEXT NOT NULL, instance TEXT NOT NULL,
 record TEXT NOT NULL CHECK(length(record)<=4096),
 lease TEXT UNIQUE CHECK(lease IS NULL OR (length(lease)>0 AND length(lease)<=256)),
 PRIMARY KEY(account,region,instance));
