CREATE TABLE IF NOT EXISTS aws_ssm_inventory(
	region TEXT NOT NULL, instance TEXT NOT NULL, type TEXT NOT NULL,
	fence TEXT NOT NULL, nonce TEXT NOT NULL, attributes TEXT NOT NULL,
	content TEXT NOT NULL CHECK(length(CAST(content AS BLOB))<=524288),
	PRIMARY KEY(region,instance,type));
CREATE TRIGGER IF NOT EXISTS aws_ssm_inventory_lease_change
AFTER UPDATE OF record,lease ON aws_ec2_guest_leases
WHEN OLD.record IS NOT NEW.record OR OLD.lease IS NOT NEW.lease
BEGIN
	DELETE FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance;
	SELECT CASE WHEN EXISTS(SELECT 1 FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance)
		THEN RAISE(ABORT,'inventory retirement not acknowledged') END;
END;
CREATE TRIGGER IF NOT EXISTS aws_ssm_inventory_lease_delete
AFTER DELETE ON aws_ec2_guest_leases
BEGIN
	DELETE FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance;
	SELECT CASE WHEN EXISTS(SELECT 1 FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance)
		THEN RAISE(ABORT,'inventory retirement not acknowledged') END;
END;
