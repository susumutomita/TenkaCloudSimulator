CREATE TABLE IF NOT EXISTS aws_ec2_vm_backend_intents(account TEXT NOT NULL,region TEXT NOT NULL,instance TEXT NOT NULL,intent TEXT NOT NULL,prepared TEXT,PRIMARY KEY(account,region,instance));
