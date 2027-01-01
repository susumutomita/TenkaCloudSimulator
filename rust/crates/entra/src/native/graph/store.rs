//! The kept part of a directory: the registrations from the template without
//! their keys, the claims policies and the synthetic user.
use super::{
    Names, State,
    answer::encode,
    applications::App,
    new_id,
    policies::{Policy, compile},
};
use rusqlite::{Connection, Params, Row, Transaction, TransactionBehavior, params};
use serde::{Deserialize, Serialize};
use std::sync::Arc;
use tenka_sim_rules::entra::directory::{MAX_APPLICATIONS, MAX_DEFINITION_BYTES, Settings};

const SCHEMA: [&str; 5] = [
    "CREATE TABLE IF NOT EXISTS entra_directory (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1), tenant TEXT NOT NULL UNIQUE,
    subject TEXT NOT NULL, generation TEXT NOT NULL)",
    "CREATE TABLE IF NOT EXISTS entra_saml (
    object TEXT PRIMARY KEY, tenant TEXT NOT NULL REFERENCES entra_directory(tenant),
    client TEXT NOT NULL UNIQUE, name TEXT NOT NULL, principal TEXT NOT NULL UNIQUE,
    role TEXT NOT NULL UNIQUE, mode TEXT NOT NULL CHECK(mode IN ('','saml')),
    required INTEGER NOT NULL CHECK(required IN (0,1)), assignment TEXT NOT NULL)",
    "CREATE TABLE IF NOT EXISTS entra_claims (id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES entra_directory(tenant),name TEXT NOT NULL,definition TEXT NOT NULL)",
    "CREATE TABLE IF NOT EXISTS entra_claim_refs (object TEXT PRIMARY KEY REFERENCES entra_saml(object) ON DELETE CASCADE,policy TEXT NOT NULL REFERENCES entra_claims(id))",
    "CREATE TRIGGER IF NOT EXISTS entra_claim_cleanup AFTER DELETE ON entra_saml BEGIN DELETE FROM entra_claim_refs WHERE object=OLD.object; END",
];

/// The database of the current owner. Every write checks that no other owner
/// came after it.
pub(super) struct Store {
    db: Connection,
    generation: String,
}

/// The stored form of the sign-on settings.
#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields, rename_all = "camelCase")]
struct Stored {
    #[serde(skip_serializing_if = "Vec::is_empty")]
    identifier_uris: Vec<String>,
    #[serde(skip_serializing_if = "String::is_empty")]
    group_membership_claims: String,
    #[serde(skip_serializing_if = "unset")]
    requested_access_token_version: u8,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    redirect_uris: Vec<String>,
    #[serde(skip_serializing_if = "String::is_empty")]
    home_page_url: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    login_url: String,
}

fn unset(version: &u8) -> bool {
    *version == 0
}

fn write_settings(settings: &Settings) -> Option<String> {
    let settings = settings.clone();
    let stored = Stored {
        identifier_uris: settings.identifiers,
        group_membership_claims: settings.group_claims,
        requested_access_token_version: settings.token_version,
        redirect_uris: settings.redirects,
        home_page_url: settings.home_page,
        login_url: settings.login,
    };
    encode(&stored).ok()
}

/// Accepts exactly what a request can store: the values pass the checks of a
/// request, and saving them again gives the same text.
fn read_settings(text: &str) -> Option<Settings> {
    let stored: Stored = serde_json::from_str(text).ok()?;
    let settings = Settings {
        identifiers: stored.identifier_uris,
        group_claims: stored.group_membership_claims,
        token_version: stored.requested_access_token_version,
        redirects: stored.redirect_uris,
        home_page: stored.home_page_url,
        login: stored.login_url,
    };
    (settings.valid() && write_settings(&settings)? == text).then_some(settings)
}

/// SQLite can hold bytes next to the same text, also in a unique column. Every
/// text column must hold text.
const MIXED: &str = "SELECT EXISTS(SELECT 1 FROM (
    SELECT typeof(tenant)||typeof(subject)||typeof(generation) AS types FROM entra_directory
    UNION ALL SELECT typeof(object)||typeof(tenant)||typeof(client)||typeof(name)||typeof(principal)||typeof(role)||typeof(mode)||typeof(assignment)||typeof(settings) FROM entra_saml
    UNION ALL SELECT typeof(id)||typeof(tenant)||typeof(name)||typeof(definition) FROM entra_claims
    UNION ALL SELECT typeof(object)||typeof(policy) FROM entra_claim_refs)
   WHERE replace(types,'text','')<>'')";

impl State {
    /// Takes over a database and everything that it keeps.
    pub(super) fn load(&mut self, mut db: Connection) -> Result<(), String> {
        let generation = new_id(&self.host).map_err(|_| "no random values".to_owned())?;
        let failed = |error: rusqlite::Error| error.to_string();
        let tx = db
            .transaction_with_behavior(TransactionBehavior::Immediate)
            .map_err(failed)?;
        let names = own(&tx, &self.names, &generation).map_err(failed)?;
        if tx.query_row(MIXED, [], |row| row.get(0)).map_err(failed)? {
            return Err("stored text must have the type text".into());
        }
        self.load_applications(&tx, &names)?;
        self.load_policies(&tx, &names)?;
        tx.commit().map_err(failed)?;
        self.names = Arc::new(names);
        self.store = Some(Store { db, generation });
        Ok(())
    }

    fn load_applications(&mut self, tx: &Transaction<'_>, names: &Names) -> Result<(), String> {
        let rows = select(
            tx,
            "SELECT object,client,name,principal,role,mode,required,assignment,settings
   FROM entra_saml WHERE tenant=? LIMIT ?",
            params![names.tenant, MAX_APPLICATIONS as i64 + 1],
            |row| {
                let optional = |column| -> rusqlite::Result<Option<String>> {
                    let text: String = row.get(column)?;
                    Ok((!text.is_empty()).then_some(text))
                };
                let app = App {
                    id: row.get(0)?,
                    client: row.get(1)?,
                    name: row.get(2)?,
                    principal: optional(3)?,
                    role: Some(row.get(4)?),
                    saml: row.get::<_, String>(5)? == "saml",
                    required: row.get(6)?,
                    assignment: optional(7)?,
                    ..App::default()
                };
                Ok((app, row.get::<_, String>(8)?))
            },
        )?;
        for (mut app, settings) in rows {
            app.settings = read_settings(&settings).ok_or("invalid stored application settings")?;
            // A lookup ignores the case of a client ID.
            if !client_id(&app.client) {
                return Err("invalid stored client ID".into());
            }
            if self.identifier_taken(&app) {
                return Err("duplicate stored identifier URI".into());
            }
            if self.apps.len() >= MAX_APPLICATIONS {
                return Err("directory capacity exceeded".into());
            }
            self.apps.insert(app.id.clone(), app);
        }
        Ok(())
    }

    fn load_policies(&mut self, tx: &Transaction<'_>, names: &Names) -> Result<(), String> {
        let rows = select(
            tx,
            "SELECT id,name,definition FROM entra_claims WHERE tenant=? LIMIT ?",
            params![names.tenant, MAX_APPLICATIONS as i64 + 1],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )?;
        for (id, name, definition) in rows {
            let (id, name, definition): (String, String, String) = (id, name, definition);
            let mapping = compile(&definition).filter(|_| {
                !id.is_empty()
                    && !name.is_empty()
                    && definition.len() <= MAX_DEFINITION_BYTES
                    && self.policies.len() < MAX_APPLICATIONS
            });
            let policy = Policy {
                mapping: mapping.ok_or("invalid stored claims policy")?,
                id: id.clone(),
                name,
                definition,
            };
            self.policies.insert(id, policy);
        }
        let references = "SELECT object,policy FROM entra_claim_refs";
        for (object, policy) in select(tx, references, [], |row| Ok((row.get(0)?, row.get(1)?)))? {
            let (object, policy): (String, String) = (object, policy);
            match self.apps.get_mut(&object) {
                Some(app) if self.policies.contains_key(&policy) => app.policy = Some(policy),
                _ => return Err("invalid stored claims reference".into()),
            }
        }
        Ok(())
    }
}

/// Creates missing tables and registers the new owner. The first names stay.
fn own(tx: &Transaction<'_>, new: &Names, generation: &str) -> rusqlite::Result<Names> {
    for statement in SCHEMA {
        tx.execute_batch(statement)?;
    }
    // Databases of earlier releases have no settings column.
    let migrated: bool = tx.query_row(
        "SELECT COUNT(*) FROM pragma_table_info('entra_saml') WHERE name='settings'",
        [],
        |row| row.get(0),
    )?;
    if !migrated {
        tx.execute_batch("ALTER TABLE entra_saml ADD COLUMN settings TEXT NOT NULL DEFAULT '{}'")?;
    }
    tx.query_row(
        "INSERT INTO entra_directory VALUES(1,?,?,?)
   ON CONFLICT(singleton) DO UPDATE SET generation=excluded.generation
   RETURNING CAST(tenant AS TEXT),CAST(subject AS TEXT)",
        params![new.tenant, new.user, generation],
        |row| {
            Ok(Names {
                tenant: row.get(0)?,
                graph: new.graph.clone(),
                user: row.get(1)?,
            })
        },
    )
}

fn select<T>(
    tx: &Transaction<'_>,
    query: &str,
    values: impl Params,
    row: impl FnMut(&Row<'_>) -> rusqlite::Result<T>,
) -> Result<Vec<T>, String> {
    let read = || -> rusqlite::Result<_> { tx.prepare(query)?.query_map(values, row)?.collect() };
    read().map_err(|error| error.to_string())
}

/// Hexadecimal digits in lower case in the groups of a UUID.
fn client_id(id: &str) -> bool {
    id.len() == 36
        && id.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            _ => matches!(b, b'0'..=b'9' | b'a'..=b'f'),
        })
}

impl Store {
    pub fn current(&self, tenant: &str) -> bool {
        self.db
            .query_row(
                "SELECT generation FROM entra_directory WHERE tenant=?",
                [tenant],
                |row| row.get::<_, String>(0),
            )
            .is_ok_and(|owner| owner == self.generation)
    }

    /// Whether a statement changed exactly one row.
    fn persist(&self, statement: &str, values: impl Params) -> bool {
        self.db
            .execute(statement, values)
            .is_ok_and(|changed| changed == 1)
    }

    pub fn save(&self, app: &App, tenant: &str) -> bool {
        let Some(settings) = write_settings(&app.settings) else {
            return false;
        };
        self.persist(
            "INSERT INTO entra_saml
    (object,tenant,client,name,principal,role,mode,required,assignment,settings)
    SELECT ?,tenant,?,?,?,?,?,?,?,? FROM entra_directory WHERE tenant=? AND generation=?
    ON CONFLICT(object) DO UPDATE SET name=excluded.name,mode=excluded.mode,required=excluded.required,assignment=excluded.assignment,settings=excluded.settings
    WHERE tenant=excluded.tenant AND client=excluded.client AND principal=excluded.principal AND role=excluded.role",
            params![
                app.id,
                app.client,
                app.name,
                app.principal.as_deref().unwrap_or_default(),
                app.role,
                if app.saml { "saml" } else { "" },
                app.required,
                app.assignment.as_deref().unwrap_or_default(),
                settings,
                tenant,
                self.generation,
            ],
        )
    }

    pub fn erase(&self, object: &str, tenant: &str) -> bool {
        self.persist(
            "DELETE FROM entra_saml WHERE object=? AND tenant=?
  AND EXISTS (SELECT 1 FROM entra_directory WHERE generation=?)",
            params![object, tenant, self.generation],
        )
    }

    pub fn add_policy(&self, policy: &Policy, tenant: &str) -> bool {
        self.persist(
            "INSERT INTO entra_claims SELECT ?,tenant,?,? FROM entra_directory WHERE tenant=? AND generation=?",
            params![policy.id, policy.name, policy.definition, tenant, self.generation],
        )
    }

    /// Attaches the next policy to an application without one, or takes the
    /// attached one away.
    pub fn refer(
        &self,
        object: &str,
        attached: Option<&str>,
        next: Option<&str>,
        tenant: &str,
    ) -> bool {
        match next {
            None => self.persist(
                "DELETE FROM entra_claim_refs WHERE object=? AND policy=? AND EXISTS (SELECT 1 FROM entra_directory WHERE tenant=? AND generation=?)",
                params![object, attached, tenant, self.generation],
            ),
            Some(policy) => self.persist(
                "INSERT INTO entra_claim_refs SELECT s.object,p.id FROM entra_saml s JOIN entra_claims p ON p.tenant=s.tenant JOIN entra_directory d ON d.tenant=s.tenant WHERE s.object=? AND p.id=? AND d.tenant=? AND d.generation=?",
                params![object, policy, tenant, self.generation],
            ),
        }
    }
}
