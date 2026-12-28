CREATE TABLE IF NOT EXISTS aws_ec2_guest_attachments (
 account TEXT NOT NULL,region TEXT NOT NULL,instance TEXT NOT NULL,
 profile_name TEXT NOT NULL,profile_id TEXT NOT NULL,lease TEXT NOT NULL UNIQUE,
 record TEXT NOT NULL CHECK(length(record)<=32768),
 state TEXT NOT NULL CHECK(state IN ('preparing','attached','seal_pending','locally_drained')),
 revision INTEGER NOT NULL CHECK(revision>0), PRIMARY KEY(account,region,instance));
