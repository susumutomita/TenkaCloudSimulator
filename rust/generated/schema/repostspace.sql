CREATE TABLE aws_repost_member_ids (
 principal TEXT PRIMARY KEY, accessor TEXT UNIQUE NOT NULL
);
CREATE TABLE aws_repost_questions (
 seq INTEGER PRIMARY KEY,
 channel TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT UNIQUE NOT NULL, author TEXT NOT NULL REFERENCES aws_repost_member_ids(accessor),
 title TEXT NOT NULL, body TEXT NOT NULL, created TEXT NOT NULL
);
CREATE INDEX aws_repost_questions_channel ON aws_repost_questions(channel,seq);
