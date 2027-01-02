//! The code of a version. It is read once from Amazon S3, as the execution
//! role, and kept with the version whatever happens to the object later.
use super::{
    config::{self, Package},
    state,
};
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{self, internal},
    dispatch::Fields,
    guest::{Interpreter, Stored},
    lookup::Lookup,
    mutation,
    references::Result,
};

/// The service that an execution role trusts.
const PRINCIPAL: &str = "bedrock-agentcore.amazonaws.com";
/// Takes the place of the server part of the bedrock_agentcore package.
const ADAPTER: (&str, &[u8]) = (
    "_tcsim_agentcore.py",
    include_bytes!("../../../../../internal/aws/agentcore_adapter.py"),
);
pub const HANDLER: &str = "_tcsim_agentcore.handle";
/// The limit of a function package.
const PACKAGE_BYTES: i64 = 256 << 10;
/// The code of all runtimes together.
const STORE_BYTES: usize = 64 << 20;

/// What came of the code of a version.
pub enum Code {
    Bundle(Vec<u8>),
    /// Why there is none, in words for the owner of the runtime.
    Problem(String),
}

/// Whether AgentCore may assume the role, and what the role then allows.
pub fn role(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    role: &str,
) -> Result<std::result::Result<attach::Allows, String>> {
    let allows = attach::platform(q).service_role(tx, role, PRINCIPAL)?;
    Ok(allows.ok_or_else(|| {
        format!("The execution role does not exist in this account or does not trust {PRINCIPAL} without a condition.")
    }))
}

/// The package as its execution role reads it.
fn read(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    package: &Package<'_>,
) -> Result<std::result::Result<Vec<u8>, String>> {
    let allows = match role(q, tx, package.role)? {
        Ok(allows) => allows,
        Err(problem) => return Ok(Err(problem)),
    };
    let Package {
        bucket,
        key,
        version,
        ..
    } = *package;
    let action = if version.is_empty() {
        "s3:GetObject"
    } else {
        "s3:GetObjectVersion"
    };
    if !allows(action, &format!("arn:aws:s3:::{bucket}/{key}")) {
        return Ok(Err(format!(
            "The execution role does not allow {action} on the code package."
        )));
    }
    let object = (bucket, key, version);
    let found = attach::platform(q).object_version(tx, &q.call.region, object, PACKAGE_BYTES)?;
    Ok(match found {
        Stored::Data(data) => Ok(data),
        Stored::Missing => {
            Err("The code package does not exist in an Amazon S3 bucket of this Region.".into())
        }
        Stored::TooLarge => Err(format!(
            "The code package is larger than {} KiB, the simulator's limit.",
            PACKAGE_BYTES >> 10
        )),
    })
}

/// Read the package of a version and make the bundle that the sandbox runs.
pub fn fetch(
    q: &Lookup<'_, '_, '_, '_>,
    interpreter: &dyn Interpreter,
    package: &Package<'_>,
) -> Result<Code> {
    let tx = mutation::begin(q.call.request, q.db)?;
    let data = match read(q, &tx, package)? {
        Ok(data) => data,
        Err(problem) => return Ok(Code::Problem(problem)),
    };
    mutation::commit(q.call.request, tx)?;
    Ok(match interpreter.bundle(&data, ADAPTER, HANDLER) {
        None => Code::Problem("The code package is not a ZIP the sandbox takes: at most 256 KiB, 63 entries and 1 MiB unzipped with the simulator's module, holding only Python sources, requirements.txt and *.dist-info metadata.".into()),
        Some((_, files)) if !files.iter().any(|file| file == package.entry) => {
            Code::Problem("The code package does not hold the file that entryPoint names.".into())
        }
        Some((bundle, _)) => Code::Bundle(bundle),
    })
}

/// Read the code of a new version. The request is accepted whatever comes of
/// it. Nothing is read for a version that can never run.
pub fn deploy(q: &Lookup<'_, '_, '_, '_>, config: &Fields) -> Result<Option<Code>> {
    let Some(interpreter) = attach::platform(q).interpreter() else {
        return Ok(None);
    };
    match config::package(config) {
        Some(package) if config::unrunnable(config).is_none() => {
            fetch(q, interpreter, &package).map(Some)
        }
        _ => Ok(None),
    }
}

/// Keep the code of a version, or the problem that it failed with. What is
/// stored first stays, because a version never changes.
pub fn store(
    q: &Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    (runtime, version): (&str, i64),
    code: Option<&Code>,
) -> Result<()> {
    let Some(code) = code else {
        return Ok(());
    };
    let stored: i64 = tx.query_row(
        "SELECT coalesce(sum(length(bundle)),0) FROM aws_agentcore_code",
        [],
        |row| row.get(0),
    )?;
    let stored = usize::try_from(stored).map_err(|_| internal())?;
    let (bundle, problem) = match code {
        Code::Problem(_) if stored > STORE_BYTES => (None, FULL),
        Code::Problem(problem) => (None, problem.as_str()),
        Code::Bundle(bundle) if stored + bundle.len() > STORE_BYTES => (None, FULL),
        Code::Bundle(bundle) => (Some(bundle), ""),
    };
    tx.execute(
        "INSERT INTO aws_agentcore_code(region, runtime, version, bundle, problem) VALUES(?,?,?,?,?)
         ON CONFLICT(region, runtime, version) DO NOTHING",
        params![q.call.region, runtime, version, bundle, problem],
    )?;
    Ok(())
}

const FULL: &str =
    "The simulator keeps at most 64 MiB of agent code. Delete agent runtimes to make room.";

/// What is stored for a version, if its code was ever read.
pub fn load(
    tx: &rusqlite::Connection,
    region: &str,
    runtime: &str,
    version: i64,
) -> Result<Option<Code>> {
    let found = tx
        .query_row(
            "SELECT bundle, problem FROM aws_agentcore_code WHERE region=? AND runtime=? AND version=?",
            params![region, runtime, version],
            |row| {
                Ok(match row.get::<_, Option<Vec<u8>>>(0)? {
                    Some(bundle) => Code::Bundle(bundle),
                    None => Code::Problem(row.get(1)?),
                })
            },
        )
        .optional()?;
    Ok(found)
}

/// Why the last change of an endpoint failed, or why the simulator cannot run
/// its version although the endpoint is ready.
pub fn failure(
    q: &Lookup<'_, '_, '_, '_>,
    runtime: &str,
    endpoint: &state::Endpoint,
) -> Result<Option<String>> {
    let status = endpoint.change.status(state::millis(q.env.now));
    if status != "READY" {
        return Ok(state::settled(status).then(|| endpoint.change.problem.clone()));
    }
    let version = state::version(q.db, &q.call.region, runtime, endpoint.target)?;
    Ok(config::unrunnable(&version.config).map(str::to_owned))
}
