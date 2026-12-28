CREATE TABLE IF NOT EXISTS aws_ssm_commands (
 id TEXT PRIMARY KEY, record TEXT NOT NULL CHECK(length(CAST(record AS BLOB))<=2097152));
 CREATE TABLE IF NOT EXISTS aws_ssm_command_tokens (token TEXT PRIMARY KEY, command_id TEXT NOT NULL REFERENCES aws_ssm_commands(id));
 CREATE TABLE IF NOT EXISTS aws_ssm_command_pages (token TEXT PRIMARY KEY, record TEXT NOT NULL CHECK(length(CAST(record AS BLOB))<=8388608));
