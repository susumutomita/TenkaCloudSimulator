//! SQLite state shared by all enabled providers. The seven startup switches
//! correspond to the groups in the Go export (generated/schema/startup.json).
use rusqlite::Connection;
pub use tenka_sim_core::schema::Database;
use tenka_sim_core::schema::{self, Result};
#[cfg(feature = "gcp-datastudio")]
pub use tenka_sim_gcp::datastudio::AssetsFile;
pub use tenka_sim_rules::startup::standalone::Sakura;

#[derive(Debug, Default, Clone, Copy)]
pub struct Options<'a> {
    /// Owner of the Google Cloud project and of the Azure account.
    pub cloud_owner: Option<&'a str>,
    /// ID and number of the Google Cloud project.
    pub gcp_project: Option<(&'a str, &'a str)>,
    pub sakura: Option<Sakura<'a>>,
    pub cost_explorer: bool,
    pub license_manager: bool,
    /// Product IDs enrolled besides the standard one.
    pub license_products: &'a [String],
    pub firebase_storage: bool,
    pub telco_automation: bool,
    pub rosa: Option<&'a str>,
    pub vmware_cloud: Option<&'a str>,
    /// Enabled principal=accessor bindings in command-line order. A binding
    /// omitted at restart stays reserved in the database but is inactive.
    pub repostspace: &'a [String],
    /// Without a file, Data Studio keeps the assets that the database has.
    #[cfg(feature = "gcp-datastudio")]
    pub data_studio: Option<&'a AssetsFile>,
}

pub fn memory(options: &Options<'_>, host: &dyn crate::Host) -> Result<Connection> {
    schema::initialize(Connection::open_in_memory()?, |tx| {
        setup(tx, options, Some(host))
    })
}
#[cfg(not(target_family = "wasm"))]
pub fn open(
    path: &std::path::Path,
    options: &Options<'_>,
    host: &dyn crate::Host,
) -> Result<Connection> {
    schema::open_file(path, |tx| setup(tx, options, Some(host)))
}
#[cfg(all(test, not(target_family = "wasm")))]
fn unbound_file(path: &std::path::Path, options: &Options<'_>) -> Result<Connection> {
    schema::open_file(path, |tx| setup(tx, options, None))
}
fn setup(
    tx: &rusqlite::Transaction<'_>,
    options: &Options<'_>,
    host: Option<&dyn crate::Host>,
) -> Result<()> {
    #[cfg(has_gcp)]
    if let Some((id, number)) = options.gcp_project {
        tenka_sim_gcp::PROJECT.choose(id)?;
        tenka_sim_gcp::NUMBER.choose(number)?;
    }
    if let Some(owner) = options.cloud_owner {
        #[cfg(has_gcp)]
        tenka_sim_gcp::OWNER.choose(owner)?;
        #[cfg(feature = "azure")]
        tenka_sim_azure::OWNER.choose(owner)?;
        #[cfg(not(any(has_gcp, feature = "azure")))]
        let _ = owner;
    }
    // Inspect existing namespaces before IF NOT EXISTS can create a
    // missing half of a pair. Never adopt even an empty unbound pair.
    #[cfg(feature = "sakura")]
    let new_namespaces = options
        .sakura
        .map(|scope| {
            tenka_sim_sakura::schema::check(
                tx,
                [scope.environment, scope.project, scope.zone, scope.owner],
            )
        })
        .transpose()?;
    // Legacy catalogs have no trustworthy creation date. Record the
    // origin of a new one in the same transaction as the catalog DDL.
    #[cfg(has_catalog)]
    let new_catalog = tenka_sim_aws::schema::is_fresh(tx)?;
    #[cfg(feature = "gcp-eventarc")]
    tenka_sim_gcp::eventarc::unwatch(tx)?;
    for (enabled, sql) in include!(concat!(env!("OUT_DIR"), "/startup.rs")) {
        if enabled {
            if sql.is_empty() {
                return Err("startup option requires a provider omitted from this build".into());
            }
            tx.execute_batch(sql)?;
        }
    }
    #[cfg(feature = "sakura")]
    if let (Some(scope), Some(new)) = (options.sakura, new_namespaces) {
        tenka_sim_sakura::schema::bind(
            tx,
            [scope.environment, scope.project, scope.zone, scope.owner],
            new,
        )?;
    }
    #[cfg(feature = "partners")]
    if let Some(owner) = options.rosa {
        tenka_sim_partners::schema::bind(tx, owner)?;
    }
    #[cfg(feature = "aws")]
    if !options.repostspace.is_empty() {
        tenka_sim_aws::schema::bind_repost_members(tx, options.repostspace)?;
    }
    if let Some(host) = host {
        #[cfg(feature = "vmware-cloud")]
        if options.vmware_cloud.is_some() {
            tenka_sim_partners::vmware_cloud::initialize(tx, host)?;
        }
        #[cfg(has_catalog)]
        {
            if new_catalog {
                tenka_sim_aws::schema::bind_origin(tx, host)?;
            }
            #[cfg(not(feature = "aws"))]
            tenka_sim_aws::schema::bind_sequence(tx)?;
            #[cfg(feature = "aws")]
            tenka_sim_aws::schema::bind(tx, host)?;
        }
        #[cfg(all(feature = "aws-lambda", not(feature = "aws")))]
        tenka_sim_aws::schema::bind_logs(tx, host)?;
        #[cfg(all(feature = "aws-kms", not(feature = "aws")))]
        tenka_sim_aws::schema::bind_kms(tx, host)?;
        #[cfg(any(has_catalog, feature = "aws-lambda"))]
        tenka_sim_aws::iam::bind(tx, host)?;
        #[cfg(has_gcp)]
        tenka_sim_gcp::schema::bind(tx, host)?;
        #[cfg(all(feature = "gcp-kms", not(target_family = "wasm")))]
        tenka_sim_gcp::kms::bind(tx, host)?;
        #[cfg(feature = "gcp-secretmanager")]
        tenka_sim_gcp::secretmanager::bind(tx, host)?;
        #[cfg(feature = "gcp-licensemanager")]
        tenka_sim_gcp::licensemanager::bind(
            tx,
            host,
            options.license_manager,
            options.license_products,
        )?;
        #[cfg(feature = "gcp-firebasestorage")]
        if options.firebase_storage {
            tenka_sim_gcp::firebasestorage::bind(tx)?;
        }
        #[cfg(feature = "gcp-telcoautomation")]
        if options.telco_automation {
            tenka_sim_gcp::telcoautomation::bind(tx)?;
        }
        #[cfg(feature = "gcp-datastudio")]
        tenka_sim_gcp::datastudio::bind(tx, options.data_studio)?;
        #[cfg(feature = "azure")]
        tenka_sim_azure::schema::bind(tx, host)?;
        #[cfg(not(any(feature = "azure", has_gcp, feature = "aws", feature = "aws-lambda")))]
        let _ = host;
    }
    Ok(())
}
#[cfg(all(test, not(target_family = "wasm")))]
mod tests {
    use super::unbound_file as open;
    use super::*;
    use std::time::Duration;

    #[cfg(all(feature = "gcp-cloudscheduler", not(feature = "gcp")))]
    #[test]
    fn scheduler_profile_keeps_pubsub_tables() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let db = open(&dir.path().join("state.db"), &Options::default())?;
        for table in [
            "gcp_cloudscheduler_jobs",
            "gcp_pubsub_topics",
            "gcp_pubsub_messages",
            "gcp_pubsub_subscriptions",
            "gcp_pubsub_deliveries",
        ] {
            assert!(db.table_exists(None, table)?, "{table}");
        }
        assert!(!db.prepare("PRAGMA foreign_key_check")?.exists([])?);
        Ok(())
    }

    #[cfg(all(feature = "aws-ssm", not(feature = "aws")))]
    #[test]
    fn ssm_profile_keeps_referenced_keys() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let db = open(&dir.path().join("state.db"), &Options::default())?;
        assert!(!db.prepare("PRAGMA foreign_key_check")?.exists([])?);
        let table = |name| {
            db.query_row(
                "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?",
                [name],
                |r| r.get::<_, i64>(0),
            )
        };
        assert_eq!(table("aws_ssm_parameters")?, 1);
        assert_eq!(table("aws_iam_role_policies")?, 1);
        assert_eq!(table("aws_ec2_network_resources")?, 0);
        assert_eq!(table("aws_ecr_blobs")?, 0);
        Ok(())
    }

    #[cfg(feature = "aws")]
    #[test]
    fn ecr_shared_content_survives_restart_until_last_repository_is_removed() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let options = Options::default();
        let db = open(&path, &options)?;
        db.execute_batch(
            "INSERT INTO aws_ecr_blobs(id,digest,size) VALUES(1,'layer',1);
             INSERT INTO aws_ecr_parts VALUES(1,0,X'01');
             INSERT INTO aws_ecr_manifests VALUES('manifest',X'7B7D');",
        )?;
        for id in [1, 2] {
            let owner = format!("repository-{id}");
            db.execute(
                "INSERT INTO aws_catalog_resources VALUES('ecr','us-east-1','repository','',?1,?1,?1,'{}','{}',?2,1)",
                (&owner,id),
            )?;
            db.execute("INSERT INTO aws_ecr_layers VALUES(?,1)", [&owner])?;
            db.execute(
                "INSERT INTO aws_ecr_images VALUES(?,?,'manifest','application/json','',0)",
                (id, &owner),
            )?;
            db.execute(
                "INSERT INTO aws_ecr_image_layers VALUES(?,?,1)",
                (id, &owner),
            )?;
            db.execute(
                "INSERT INTO aws_ecr_tags VALUES(?,'latest','manifest')",
                [&owner],
            )?;
        }
        drop(db);
        let db = open(&path, &options)?;
        for id in [1, 2] {
            assert_eq!(
                db.execute(
                    "DELETE FROM aws_catalog_resources WHERE arn=?",
                    [format!("repository-{id}")]
                )?,
                1
            );
            for table in [
                "aws_ecr_blobs",
                "aws_ecr_parts",
                "aws_ecr_layers",
                "aws_ecr_images",
                "aws_ecr_image_layers",
                "aws_ecr_tags",
                "aws_ecr_manifests",
            ] {
                let rows: i64 =
                    db.query_row(&format!("SELECT count(*) FROM {table}"), [], |row| {
                        row.get(0)
                    })?;
                assert_eq!(rows, 2 - id, "{table}");
            }
            assert!(!db.prepare("PRAGMA foreign_key_check")?.exists([])?);
        }
        Ok(())
    }

    #[cfg(all(feature = "aws-lambda", not(feature = "aws")))]
    #[test]
    fn lambda_profile_keeps_role_policy_and_log_authority_on_reopen() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("lambda.db");
        let host = crate::NativeHost::default();
        let open_profile = || super::open(&path, &Options::default(), &host);
        let db = open_profile()?;
        for table in [
            "aws_lambda_functions",
            "aws_lambda_resource_policies",
            "aws_lambda_urls",
            "aws_iam_instance_profile_roles",
            "aws_logs_function_events",
            "aws_cloudtrail_events",
            "aws_ssm_parameters",
            "aws_cfn_ownership",
            "aws_s3_versions",
        ] {
            assert!(db.table_exists(None, table)?, "{table}");
        }
        assert!(!db.table_exists(None, "aws_ec2_network_resources")?);
        assert!(!db.prepare("PRAGMA foreign_key_check")?.exists([])?);
        let policy_count = "SELECT count(*) FROM aws_iam_managed_policy_versions";
        let count: i64 = db.query_row(policy_count, [], |row| row.get(0))?;
        assert!(count > 0);
        let key = "SELECT secret FROM aws_logs_settings WHERE id=1";
        let initial: Vec<u8> = db.query_row(key, [], |row| row.get(0))?;
        assert_eq!(initial.len(), 32);
        drop(db);
        let reopened = open_profile()?;
        assert_eq!(
            reopened.query_row(key, [], |row| row.get::<_, Vec<u8>>(0))?,
            initial
        );
        assert_eq!(
            reopened.query_row(policy_count, [], |row| row.get::<_, i64>(0))?,
            count
        );
        Ok(())
    }

    #[test]
    fn independent_writers_reserve_the_database_before_reading() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let options = Options::default();
        let mut first = open(&path, &options)?;
        let mut second = open(&path, &options)?;
        let timeout: i64 = second.pragma_query_value(None, "busy_timeout", |r| r.get(0))?;
        assert_eq!(timeout, 5000);
        second.busy_timeout(Duration::ZERO)?;
        let tx = first.transaction()?;
        let err = second.transaction().unwrap_err();
        assert_eq!(
            err.sqlite_error_code(),
            Some(rusqlite::ErrorCode::DatabaseBusy)
        );
        tx.execute("INSERT INTO identity_policies VALUES ('a','{}')", [])?;
        tx.commit()?;
        let tx = second.transaction()?;
        assert_eq!(
            tx.execute("DELETE FROM identity_policies WHERE name='a'", [])?,
            1
        );
        tx.commit()?;
        Ok(())
    }

    #[test]
    fn rejects_foreign_databases_without_changing_them() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let options = Options::default();
        assert!(open("file:state.db?mode=memory".as_ref(), &options).is_err());
        assert!(open(dir.path(), &options).is_err());
        let db = Connection::open(&path)?;
        for ddl in [
            "CREATE TABLE unrelated (id INTEGER)",
            "PRAGMA user_version=99",
            "PRAGMA user_version=1; CREATE VIEW alias AS SELECT * FROM unrelated",
        ] {
            db.execute_batch(ddl)?;
            let before: i64 = db.pragma_query_value(None, "data_version", |r| r.get(0))?;
            assert!(open(&path, &options).is_err());
            let after: i64 = db.pragma_query_value(None, "data_version", |r| r.get(0))?;
            assert_eq!(before, after);
        }
        Ok(())
    }

    #[cfg(feature = "sakura")]
    #[test]
    fn sakura_never_adopts_unbound_or_mismatched_state() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let scope = Sakura {
            environment: "local",
            project: "team",
            zone: "is1a",
            owner: "alice",
        };
        let options = Options {
            sakura: Some(scope),
            ..Options::default()
        };
        let db = open(&path, &options)?;
        let changed = Options {
            sakura: Some(Sakura {
                owner: "bob",
                ..scope
            }),
            ..options
        };
        assert!(open(&path, &changed).is_err());
        drop(open(&path, &options)?);
        db.execute_batch("DELETE FROM sakura_disk_scope")?;
        assert!(open(&path, &options).is_err());
        let count: i64 =
            db.query_row("SELECT count(*) FROM sakura_disk_scope", [], |r| r.get(0))?;
        assert_eq!(count, 0);
        Ok(())
    }

    #[cfg(feature = "aws")]
    #[test]
    fn repost_members_preserve_omitted_bindings_and_roll_back_failed_batches() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let restart = |repostspace: &[String]| {
            open(
                &path,
                &Options {
                    repostspace,
                    ..Options::default()
                },
            )
        };
        let alice = ["alice=user-1".to_owned()];
        drop(restart(&alice)?);
        drop(restart(&[])?);
        for invalid in ["alice=user-2", "carol=user-1", "bob=user-3"] {
            assert!(restart(&["bob=user-2".into(), invalid.into()]).is_err());
        }
        let db = restart(&alice)?;
        let rows: i64 = db.query_row("SELECT count(*) FROM aws_repost_member_ids", [], |r| {
            r.get(0)
        })?;
        assert_eq!(rows, 1);
        drop(db);

        let rest: Vec<_> = (2..=1000)
            .map(|id| format!("participant-{id}=user-{id}"))
            .collect();
        drop(restart(&rest)?);
        assert!(restart(&["extra=user-1001".into()]).is_err());
        let db = restart(&alice)?;
        let count: i64 = db.query_row("SELECT count(*) FROM aws_repost_member_ids", [], |r| {
            r.get(0)
        })?;
        assert_eq!(count, 1000);
        Ok(())
    }

    #[cfg(feature = "partners")]
    #[test]
    fn rosa_keeps_the_first_owner() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("state.db");
        let options = Options {
            rosa: Some("alice"),
            ..Options::default()
        };
        drop(open(&path, &options)?);
        assert!(
            open(
                &path,
                &Options {
                    rosa: Some("bob"),
                    ..options
                }
            )
            .is_err()
        );
        drop(open(&path, &options)?);
        Ok(())
    }
}
