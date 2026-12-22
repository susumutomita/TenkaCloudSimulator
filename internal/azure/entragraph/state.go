package entragraph

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
)

// Open keeps non-secret template registrations and the single synthetic
// subject in a dedicated SQLite database. A new owner retires the previous
// generation. Tokens, passwords, operator access and signing pins never reload.
func Open(db *sql.DB) (*Directory, string, error) {
	if db == nil {
		return nil, "", errors.New("a private directory database is required")
	}
	d, operator := New()
	d.db, d.generation = db, id()
	tx, err := db.Begin()
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	for _, schema := range []string{
		`CREATE TABLE IF NOT EXISTS entra_directory (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1), tenant TEXT NOT NULL UNIQUE,
    subject TEXT NOT NULL, generation TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS entra_saml (
    object TEXT PRIMARY KEY, tenant TEXT NOT NULL REFERENCES entra_directory(tenant),
    client TEXT NOT NULL UNIQUE, name TEXT NOT NULL, principal TEXT NOT NULL UNIQUE,
    role TEXT NOT NULL UNIQUE, mode TEXT NOT NULL CHECK(mode IN ('','saml')),
    required INTEGER NOT NULL CHECK(required IN (0,1)), assignment TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS entra_claims (id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES entra_directory(tenant),name TEXT NOT NULL,definition TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS entra_claim_refs (object TEXT PRIMARY KEY REFERENCES entra_saml(object) ON DELETE CASCADE,policy TEXT NOT NULL REFERENCES entra_claims(id))`,
		`CREATE TRIGGER IF NOT EXISTS entra_claim_cleanup AFTER DELETE ON entra_saml BEGIN DELETE FROM entra_claim_refs WHERE object=OLD.object; END`,
	} {
		if _, err := tx.Exec(schema); err != nil {
			return nil, "", err
		}
	}
	// Databases of earlier releases have no settings column.
	var migrated bool
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('entra_saml') WHERE name='settings'`).Scan(&migrated); err != nil {
		return nil, "", err
	}
	if !migrated {
		if _, err := tx.Exec(`ALTER TABLE entra_saml ADD COLUMN settings TEXT NOT NULL DEFAULT '{}'`); err != nil {
			return nil, "", err
		}
	}
	err = tx.QueryRow(`INSERT INTO entra_directory VALUES(1,?,?,?)
   ON CONFLICT(singleton) DO UPDATE SET generation=excluded.generation
   RETURNING tenant,subject`, d.TenantID, d.user, d.generation).Scan(&d.TenantID, &d.user)
	if err != nil {
		return nil, "", err
	}
	// SQLite can hold bytes next to the same text, also in a unique column. Both
	// would become one value here. Every text column must hold text.
	var mixed bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM (
    SELECT typeof(tenant)||typeof(subject)||typeof(generation) AS types FROM entra_directory
    UNION ALL SELECT typeof(object)||typeof(tenant)||typeof(client)||typeof(name)||typeof(principal)||typeof(role)||typeof(mode)||typeof(assignment)||typeof(settings) FROM entra_saml
    UNION ALL SELECT typeof(id)||typeof(tenant)||typeof(name)||typeof(definition) FROM entra_claims
    UNION ALL SELECT typeof(object)||typeof(policy) FROM entra_claim_refs)
   WHERE replace(types,'text','')<>'')`).Scan(&mixed); err != nil {
		return nil, "", err
	}
	if mixed {
		return nil, "", errors.New("stored text must have the type text")
	}
	rows, err := tx.Query(`SELECT object,client,name,principal,role,mode,required,assignment,settings
   FROM entra_saml WHERE tenant=? LIMIT ?`, d.TenantID, maxApplications+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	for rows.Next() {
		a := &application{TemplateID: nonGalleryTemplate}
		var role, stored string
		if err := rows.Scan(&a.ID, &a.AppID, &a.Name, &a.principal, &role, &a.mode, &a.required, &a.assignment, &stored); err != nil {
			return nil, "", err
		}
		if err := a.settings.load(stored); err != nil {
			return nil, "", err
		}
		// A lookup ignores the case of a client ID.
		if !storedClientID.MatchString(a.AppID) {
			return nil, "", errors.New("invalid stored client ID")
		}
		if d.identifierTaken(a) {
			return nil, "", errors.New("duplicate stored identifier URI")
		}
		if len(d.apps) >= maxApplications {
			return nil, "", errors.New("directory capacity exceeded")
		}
		a.Roles = templateRoles(role)
		d.apps[a.ID] = a
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if err := d.loadPolicies(tx); err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	return d, operator, nil
}

var storedClientID = regexp.MustCompile("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")

func (d *Directory) current() bool {
	if d.db == nil {
		return true
	}
	var owner string
	return d.db.QueryRow("SELECT generation FROM entra_directory WHERE tenant=?", d.TenantID).Scan(&owner) == nil && owner == d.generation
}

func (d *Directory) persist(query string, args ...any) bool {
	result, err := d.db.Exec(query, args...)
	if err != nil {
		return false
	}
	n, err := result.RowsAffected()
	return err == nil && n == 1
}

// The handler holds the directory mutex. Publish to readers only after the
// database has accepted a write for this owner.
func (d *Directory) save(a *application) bool {
	stored, err := json.Marshal(a.settings)
	if err != nil {
		return false
	}
	if d.db != nil && !d.persist(`INSERT INTO entra_saml
    (object,tenant,client,name,principal,role,mode,required,assignment,settings)
    SELECT ?,tenant,?,?,?,?,?,?,?,? FROM entra_directory WHERE tenant=? AND generation=?
    ON CONFLICT(object) DO UPDATE SET name=excluded.name,mode=excluded.mode,required=excluded.required,assignment=excluded.assignment,settings=excluded.settings
    WHERE tenant=excluded.tenant AND client=excluded.client AND principal=excluded.principal AND role=excluded.role`,
		a.ID, a.AppID, a.Name, a.principal, a.Roles[0].ID, a.mode, a.required, a.assignment, string(stored), d.TenantID, d.generation) {
		return false
	}
	d.apps[a.ID] = a
	return true
}

func (d *Directory) erase(a *application) bool {
	return d.db == nil || a.TemplateID == "" || d.persist(`DELETE FROM entra_saml WHERE object=? AND tenant=?
  AND EXISTS (SELECT 1 FROM entra_directory WHERE generation=?)`, a.ID, d.TenantID, d.generation)
}

func (d *Directory) loadPolicies(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT id,name,definition FROM entra_claims WHERE tenant=? LIMIT ?", d.TenantID, maxApplications+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		p := new(mappingPolicy)
		if err := rows.Scan(&p.id, &p.name, &p.definition); err != nil {
			return err
		}
		var ok bool
		p.mapping, ok = compileMapping(p.definition)
		if !ok || p.id == "" || p.name == "" || len(p.definition) > 4096 || len(d.policies) >= maxApplications {
			return errors.New("invalid stored claims policy")
		}
		d.policies[p.id] = p
	}
	if err := rows.Err(); err != nil {
		return err
	}
	refs, err := tx.Query("SELECT object,policy FROM entra_claim_refs")
	if err != nil {
		return err
	}
	defer refs.Close()
	for refs.Next() {
		var obj, key string
		if err := refs.Scan(&obj, &key); err != nil {
			return err
		}
		if d.apps[obj] == nil || d.policies[key] == nil {
			return errors.New("invalid stored claims reference")
		}
		d.apps[obj].policy = key
	}
	return refs.Err()
}
