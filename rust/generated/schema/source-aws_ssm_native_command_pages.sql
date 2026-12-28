CREATE TABLE IF NOT EXISTS aws_ssm_native_command_pages(token TEXT PRIMARY KEY,record TEXT NOT NULL CHECK(length(CAST(record AS BLOB))<=8388608));
