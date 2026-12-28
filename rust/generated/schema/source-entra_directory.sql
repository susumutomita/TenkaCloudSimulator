CREATE TABLE IF NOT EXISTS entra_directory (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1), tenant TEXT NOT NULL UNIQUE,
    subject TEXT NOT NULL, generation TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS entra_saml (
    object TEXT PRIMARY KEY, tenant TEXT NOT NULL REFERENCES entra_directory(tenant),
    client TEXT NOT NULL UNIQUE, name TEXT NOT NULL, principal TEXT NOT NULL UNIQUE,
    role TEXT NOT NULL UNIQUE, mode TEXT NOT NULL CHECK(mode IN ('','saml')),
    required INTEGER NOT NULL CHECK(required IN (0,1)), assignment TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS entra_claims (id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES entra_directory(tenant),name TEXT NOT NULL,definition TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS entra_claim_refs (object TEXT PRIMARY KEY REFERENCES entra_saml(object) ON DELETE CASCADE,policy TEXT NOT NULL REFERENCES entra_claims(id));
CREATE TRIGGER IF NOT EXISTS entra_claim_cleanup AFTER DELETE ON entra_saml BEGIN DELETE FROM entra_claim_refs WHERE object=OLD.object; END;
ALTER TABLE entra_saml ADD COLUMN settings TEXT NOT NULL DEFAULT '{}';
