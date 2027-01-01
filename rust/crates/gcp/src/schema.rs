//! Initial rows and restart checks for DefaultCloudStorageConfig.
//! Keep all project bindings independent of the current request identity.
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::schema::Result;
use tenka_sim_rules::gcp::{
    self as rules, Binding, ENVIRONMENT, NUMBER, OWNER, PROJECT, Service, Usage,
};

pub fn bind_catalog(tx: &Transaction<'_>) -> Result<()> {
    tx.execute("INSERT OR IGNORE INTO gcp_catalog_sequence VALUES(1,1)", [])?;
    Ok(())
}

pub fn bind(tx: &Transaction<'_>, host: &dyn tenka_sim_core::Host) -> Result<()> {
    bind_storage(tx)?;
    bind_catalog(tx)?;
    dns(tx, host)?;
    for (table, service) in [
        ("gcp_trace_projects", Service::Trace),
        ("gcp_profiler_projects", Service::Profiler),
        ("gcp_error_projects", Service::ErrorReporting),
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
        rules::owner(service, &saved)?;
    }
    tx.execute(
        "INSERT OR IGNORE INTO gcp_appengine_sequence VALUES(1,1)",
        [],
    )?;
    Ok(())
}

pub fn bind_storage(tx: &Transaction<'_>) -> Result<()> {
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
    rules::project(&number)?;
    rules::bucket_owners(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_storage_buckets WHERE environment=? AND project IS NOT ?)",
        [ENVIRONMENT, PROJECT],
        |r| r.get::<_, bool>(0),
    )?)?;
    rules::parents(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_storage_objects o WHERE o.environment=? AND NOT EXISTS(
         SELECT 1 FROM gcp_storage_buckets b WHERE b.environment=o.environment AND b.name=o.bucket))",
        [ENVIRONMENT], |r| r.get::<_, bool>(0),
    )?)?;
    tx.execute(
        "INSERT INTO gcp_storage_sequence(environment,next_generation) VALUES(?,0) ON CONFLICT(environment) DO NOTHING",
        [ENVIRONMENT],
    )?;
    let generation = rules::generation(
        tx.query_row(
            "SELECT next_generation FROM gcp_storage_sequence WHERE environment=?",
            [ENVIRONMENT],
            |r| r.get(0),
        )
        .ok(),
    )?;
    let buckets: i64 = tx.query_row(
        "SELECT count(*) FROM gcp_storage_buckets WHERE environment=?",
        [ENVIRONMENT],
        |r| r.get(0),
    )?;
    let usage = tx.query_row(
        "SELECT count(*), coalesce(sum(length(data)+length(CAST(metadata AS BLOB))),0),
         coalesce(max(length(data)),0), coalesce(max(generation),0)
         FROM gcp_storage_objects WHERE environment=?",
        [ENVIRONMENT],
        |r| {
            Ok(Usage {
                buckets,
                objects: r.get(0)?,
                bytes: r.get(1)?,
                largest: r.get(2)?,
                max_generation: r.get(3)?,
            })
        },
    )?;
    rules::storage_budget(&usage, generation)?;

    // The configured set has exactly one project. Removing any other saved
    // binding in this environment is also an unsupported owner migration.
    let mut statement =
        tx.prepare("SELECT project,subject FROM gcp_storage_project_owners WHERE environment=?")?;
    let mut rows = statement.query([ENVIRONMENT])?;
    let mut bound = false;
    while let Some(row) = rows.next()? {
        rules::storage_owner(row.get_ref(0)?.as_str()?, row.get_ref(1)?.as_str()?)?;
        bound = true;
    }
    if rules::storage_binding(bound, buckets)? == Binding::Create {
        let changed = tx.execute(
            "INSERT INTO gcp_storage_project_owners(environment,project,subject) VALUES(?,?,?)",
            [ENVIRONMENT, PROJECT, OWNER],
        )?;
        if changed != 1 {
            return Err("Storage mutation did not affect exactly one row".into());
        }
    }
    Ok(())
}

fn dns(tx: &Transaction<'_>, host: &dyn tenka_sim_core::Host) -> Result<()> {
    if !tx.query_row("SELECT EXISTS(SELECT 1 FROM gcp_dns_authority)", [], |r| {
        r.get::<_, bool>(0)
    })? {
        let mut key = [0u8; rules::DNS_KEY_BYTES];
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
    if rules::dns_binding(owner.as_deref())? == Binding::Create {
        let count: i64 = tx.query_row("SELECT count(*) FROM gcp_dns_projects", [], |r| r.get(0))?;
        rules::dns_capacity(count)?;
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
    rules::dns_authority(size)?;
    Ok(())
}
