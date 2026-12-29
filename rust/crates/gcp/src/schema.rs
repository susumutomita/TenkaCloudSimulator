//! Initial rows and restart checks for DefaultCloudStorageConfig.
//! Keep all project bindings independent of the current request identity.
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::schema::Result;

const ENVIRONMENT: &str = "local";
const PROJECT: &str = "tenkacloud-local";
const NUMBER: &str = "100000000001";
const OWNER: &str = "simulator-admin";

pub fn bind(tx: &Transaction<'_>, host: &dyn tenka_sim_core::Host) -> Result<()> {
    storage(tx)?;
    tx.execute("INSERT OR IGNORE INTO gcp_catalog_sequence VALUES(1,1)", [])?;
    dns(tx, host)?;
    for (table, mismatch) in [
        (
            "gcp_trace_projects",
            "Cloud Trace stored project owner differs from configuration",
        ),
        (
            "gcp_profiler_projects",
            "Cloud Profiler stored project owner differs from configuration",
        ),
        (
            "gcp_error_projects",
            "Error Reporting stored project owner does not match configuration",
        ),
    ] {
        tx.execute(
            &format!(
                "INSERT INTO {table}(project,owner) VALUES(?,?) ON CONFLICT(project) DO NOTHING"
            ),
            [PROJECT, OWNER],
        )?;
        let saved: String = tx.query_row(
            &format!("SELECT owner FROM {table} WHERE project=?"),
            [PROJECT],
            |r| r.get(0),
        )?;
        if saved != OWNER {
            return Err(mismatch.into());
        }
    }
    tx.execute(
        "INSERT OR IGNORE INTO gcp_appengine_sequence VALUES(1,1)",
        [],
    )?;
    Ok(())
}

fn storage(tx: &Transaction<'_>) -> Result<()> {
    if !tx.pragma_query_value(None, "foreign_keys", |r| r.get::<_, bool>(0))? {
        return Err("GCP Storage requires SQLite foreign keys enabled".into());
    }
    // Older Go versions did not track metadata edits. Their existing objects
    // start at metageneration 1 without changing the data generation.
    if !tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM pragma_table_info('gcp_storage_objects') WHERE name='metageneration')",
        [], |r| r.get::<_, bool>(0),
    )? {
        tx.execute("ALTER TABLE gcp_storage_objects ADD COLUMN metageneration INTEGER NOT NULL DEFAULT 1 CHECK(metageneration>0)", [])?;
    }
    tx.execute(
        "INSERT INTO gcp_storage_projects(environment,id,number) VALUES(?,?,?) ON CONFLICT(environment,id) DO NOTHING",
        [ENVIRONMENT, PROJECT, NUMBER],
    )?;
    let number: String = tx.query_row(
        "SELECT number FROM gcp_storage_projects WHERE environment=? AND id=?",
        [ENVIRONMENT, PROJECT],
        |r| r.get(0),
    )?;
    if number != NUMBER {
        return Err("persisted synthetic project binding differs from configuration".into());
    }
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_storage_buckets WHERE environment=? AND project IS NOT ?)",
        [ENVIRONMENT, PROJECT],
        |r| r.get::<_, bool>(0),
    )? {
        return Err("persisted bucket owner is not a configured synthetic project".into());
    }
    if tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_storage_objects o WHERE o.environment=? AND NOT EXISTS(
         SELECT 1 FROM gcp_storage_buckets b WHERE b.environment=o.environment AND b.name=o.bucket))",
        [ENVIRONMENT], |r| r.get::<_, bool>(0),
    )? {
        return Err("invalid persisted GCP Storage parent graph".into());
    }
    tx.execute(
        "INSERT INTO gcp_storage_sequence(environment,next_generation) VALUES(?,0) ON CONFLICT(environment) DO NOTHING",
        [ENVIRONMENT],
    )?;
    let generation: i64 = tx
        .query_row(
            "SELECT next_generation FROM gcp_storage_sequence WHERE environment=?",
            [ENVIRONMENT],
            |r| r.get(0),
        )
        .map_err(|_| "invalid persisted generation sequence")?;
    if generation < 0 {
        return Err("invalid persisted generation sequence".into());
    }
    let buckets: i64 = tx.query_row(
        "SELECT count(*) FROM gcp_storage_buckets WHERE environment=?",
        [ENVIRONMENT],
        |r| r.get(0),
    )?;
    // DefaultLimits counts UTF-8 metadata bytes toward total storage, while
    // the per-object limit applies only to its payload.
    let (objects, bytes, largest, max_generation): (i64, i64, i64, i64) = tx.query_row(
        "SELECT count(*), coalesce(sum(length(data)+length(CAST(metadata AS BLOB))),0),
         coalesce(max(length(data)),0), coalesce(max(generation),0)
         FROM gcp_storage_objects WHERE environment=?",
        [ENVIRONMENT],
        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
    )?;
    if buckets > 100
        || objects > 10_000
        || bytes > 64 << 20
        || largest > 1 << 20
        || max_generation > generation
    {
        return Err("persisted GCP Storage state exceeds configured budgets or sequence".into());
    }

    // The configured set has exactly one project. Removing any other saved
    // binding in this environment is also an unsupported owner migration.
    let mut statement =
        tx.prepare("SELECT project,subject FROM gcp_storage_project_owners WHERE environment=?")?;
    let mut rows = statement.query([ENVIRONMENT])?;
    let mut bound = false;
    while let Some(row) = rows.next()? {
        if row.get::<_, String>(0)? != PROJECT || row.get::<_, String>(1)? != OWNER {
            return Err("immutable synthetic project owner cannot be removed or changed".into());
        }
        bound = true;
    }
    if !bound {
        if buckets != 0 {
            return Err(
                "refusing adoption of preexisting unbound synthetic project buckets".into(),
            );
        }
        if tx.execute(
            "INSERT INTO gcp_storage_project_owners(environment,project,subject) VALUES(?,?,?)",
            [ENVIRONMENT, PROJECT, OWNER],
        )? != 1
        {
            return Err("Storage mutation did not affect exactly one row".into());
        }
    }
    Ok(())
}

fn dns(tx: &Transaction<'_>, host: &dyn tenka_sim_core::Host) -> Result<()> {
    if !tx.query_row("SELECT EXISTS(SELECT 1 FROM gcp_dns_authority)", [], |r| {
        r.get::<_, bool>(0)
    })? {
        let mut key = [0u8; 32];
        host.random(&mut key)?;
        tx.execute("INSERT INTO gcp_dns_authority(key) VALUES(?)", [&key])?;
    }
    let owner: Option<String> = tx
        .query_row(
            "SELECT owner FROM gcp_dns_projects WHERE project=?",
            [PROJECT],
            |r| r.get(0),
        )
        .optional()?;
    if let Some(owner) = owner {
        if owner != OWNER {
            return Err("Cloud DNS project owner migration is unsupported".into());
        }
    } else {
        let count: i64 = tx.query_row("SELECT count(*) FROM gcp_dns_projects", [], |r| r.get(0))?;
        if count >= 64 {
            return Err("The finite local Cloud DNS storage budget is exhausted.".into());
        }
        if tx.execute(
            "INSERT INTO gcp_dns_projects(project,owner) VALUES(?,?)",
            [PROJECT, OWNER],
        )? != 1
        {
            return Err("Cloud DNS state write did not change exactly one row".into());
        }
    }
    let size: i64 = tx.query_row(
        "SELECT length(CAST(key AS BLOB)) FROM gcp_dns_authority",
        [],
        |r| r.get(0),
    )?;
    if size != 32 {
        return Err("invalid persisted Cloud DNS token authority".into());
    }
    Ok(())
}
