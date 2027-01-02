//! Import and export jobs. A job runs inside the transaction that records it,
//! with the permissions of its data access role: an import reads NDJSON
//! objects of the local S3 store into the data store, an export writes the
//! resources of the data store as NDJSON objects.
use super::{
    Fail, Fields, active, invalid,
    resource::{decode, text},
    search,
    store::{self, Key, RESOURCES, Stored},
};
use http::StatusCode;
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{self, Allows, Checked, Input, Platform, internal, refuse},
    lookup::{Lookup, lookup_path},
    raw::{Raw, encode},
    references::{Error, Result},
    store::Row,
    value::{Canonical, Failure},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// The objects that one import reads.
const FILES: usize = 100;
/// The size at which an export starts a new object, so that every object fits
/// the local S3 store.
const CHUNK: usize = 4 << 20;
const MEGABYTE: f64 = (1 << 20) as f64;
const INVALID: &str = "ValidationException";

/// Why a job stops.
enum Stop {
    /// It ends as FAILED with this message and leaves nothing behind. The
    /// official pattern of a message allows letters, digits, spaces and
    /// `_.:/=+-%@` only.
    Failed(String),
    Error(Failure),
}
impl From<Failure> for Stop {
    fn from(failure: Failure) -> Self {
        Self::Error(failure)
    }
}
impl From<rusqlite::Error> for Stop {
    fn from(_: rusqlite::Error) -> Self {
        Self::Error(internal())
    }
}
fn failed<T>(message: impl Into<String>) -> std::result::Result<T, Stop> {
    Err(Stop::Failed(message.into()))
}
type Ended<T> = std::result::Result<T, Stop>;

/// Refuse what the members of a job cannot express here.
pub(super) fn check(input: &mut Fields) -> Checked {
    if input.contains_key("ValidationLevel") {
        return Err(refuse(
            INVALID,
            "ValidationLevel is not supported: the simulator applies the same bounded checks to every resource.",
        ));
    }
    let given = |path: &str| lookup_path(input, path).is_some();
    if given("InputDataConfig") && text(lookup_path(input, "InputDataConfig.S3Uri")).is_empty() {
        return Err(refuse(INVALID, "InputDataConfig needs an S3Uri."));
    }
    for member in ["JobOutputDataConfig", "OutputDataConfig"] {
        if given(member) && !given(&format!("{member}.S3Configuration.S3Uri")) {
            return Err(refuse(
                INVALID,
                format!("{member} needs an S3Configuration."),
            ));
        }
    }
    Ok(())
}

/// Keep the jobs submitted within the requested time range.
pub(super) fn submitted(input: &Input, document: &Fields) -> bool {
    let bound = |name| match input.get(name) {
        Some(Canonical::Timestamp(time)) => Some(*time),
        _ => None,
    };
    OffsetDateTime::parse(text(document.get("SubmitTime")), &Rfc3339).is_ok_and(|submitted| {
        bound("SubmittedBefore").is_none_or(|before| submitted < before)
            && bound("SubmittedAfter").is_none_or(|after| submitted > after)
    })
}

pub(super) fn import(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    job: &mut Row,
) -> Result<()> {
    run(q, tx, job, "JobOutputDataConfig", "-FHIR_IMPORT-", read)
}
pub(super) fn export(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    job: &mut Row,
) -> Result<()> {
    run(q, tx, job, "OutputDataConfig", "-FHIR_EXPORT-", write)
}

fn run(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    job: &mut Row,
    output: &str,
    suffix: &str,
    work: fn(&Job<'_, '_>, &mut Fields) -> Ended<&'static str>,
) -> Result<()> {
    let datastore = format!(
        "arn:aws:healthlake:{}:{}:datastore/fhir/{}",
        q.call.region, q.env.account, job.parent
    );
    let datastore = active(tx, &datastore, q.env.now).map_err(|fail| match fail {
        Fail::Refused(refusal) => refuse(INVALID, refusal.message),
        Fail::Full => internal(),
        Fail::Failure(failure) => failure,
    })?;
    tx.execute_batch("SAVEPOINT healthlake_job")?;
    let ended = prepare(q, tx, &datastore, &job.id, output, suffix)
        .and_then(|prepared| work(&prepared, &mut job.document));
    let status = match ended {
        Ok(status) => status,
        Err(Stop::Failed(message)) => {
            tx.execute_batch("ROLLBACK TO healthlake_job")?;
            job.document.insert("Message".into(), Raw::String(message));
            "FAILED"
        }
        Err(Stop::Error(failure)) => return Err(failure.into()),
    };
    let ended = job.document.get("SubmitTime").cloned().unwrap_or(Raw::Null);
    job.document.insert("EndTime".into(), ended);
    job.document
        .insert("JobStatus".into(), Raw::String(status.into()));
    tx.execute_batch("RELEASE healthlake_job")?;
    Ok(())
}

/// One job at work.
struct Job<'a, 't> {
    tx: &'a Transaction<'t>,
    platform: &'a dyn Platform,
    region: &'a str,
    now: OffsetDateTime,
    input: &'a Fields,
    datastore: String,
    allowed: Allows,
    /// The resolved KMS key, and where the output goes.
    key: String,
    bucket: &'a str,
    folder: String,
}

fn location(uri: &str) -> (&str, &str) {
    let path = uri.strip_prefix("s3://").unwrap_or(uri);
    path.split_once('/').unwrap_or((path, ""))
}

/// Resolve the role, the key and the output bucket of the job.
fn prepare<'a, 't>(
    q: &Lookup<'a, '_, '_, '_>,
    tx: &'a Transaction<'t>,
    datastore: &Row,
    job: &str,
    output: &str,
    suffix: &str,
) -> Ended<Job<'a, 't>> {
    let platform = attach::platform(q);
    let role = text(q.input.get("DataAccessRoleArn"));
    let Some(allowed) = platform.service_role(tx, role, "healthlake.amazonaws.com")? else {
        return failed(
            "The data access role is not a role of this account that trusts healthlake.amazonaws.com without conditions.",
        );
    };
    let target = |member: &str| {
        text(lookup_path(
            q.input,
            &format!("{output}.S3Configuration.{member}"),
        ))
    };
    let region = q.call.region.as_str();
    let Some((key, true)) = platform.kms_key(tx, region, target("KmsKeyId"))? else {
        return failed(
            "KmsKeyId does not name an enabled KMS key of this Region by its key ID or key ARN.",
        );
    };
    for action in ["kms:DescribeKey", "kms:GenerateDataKey"] {
        if !allowed(action, &key) {
            return failed(format!(
                "The data access role lacks {action} on the output key."
            ));
        }
    }
    let (bucket, prefix) = location(target("S3Uri"));
    let slash = if prefix.is_empty() || prefix.ends_with('/') {
        ""
    } else {
        "/"
    };
    let job = Job {
        tx,
        platform,
        region,
        now: q.env.now,
        input: q.input,
        datastore: datastore.arn.clone(),
        allowed,
        key,
        bucket,
        folder: format!("{prefix}{slash}{}{suffix}{job}/", datastore.id),
    };
    job.local(bucket)?;
    Ok(job)
}

impl Job<'_, '_> {
    fn local(&self, bucket: &str) -> Ended<()> {
        if self.platform.bucket(self.tx, self.region, bucket)? {
            return Ok(());
        }
        failed(format!("Bucket {bucket} does not exist in this Region."))
    }

    fn uri(&self, name: &str) -> String {
        format!("s3://{}/{}{name}", self.bucket, self.folder)
    }

    fn put(&self, name: &str, content_type: &str, data: &[u8]) -> Ended<()> {
        let key = format!("{}{name}", self.folder);
        let resource = format!("arn:aws:s3:::{}/{key}", self.bucket);
        if !(self.allowed)("s3:PutObject", &resource) {
            return failed("The data access role lacks s3:PutObject in the output location.");
        }
        let stored =
            self.platform
                .store(self.tx, self.region, self.bucket, &key, content_type, data);
        match stored {
            Err(failure) if failure.fault.kind != "internal" => {
                failed("The local S3 store refused the job output.")
            }
            stored => Ok(stored?),
        }
    }

    /// Store one line. Its status and the answer for the result file. A
    /// refused line fails alone; a full data store fails the job.
    fn line(&self, line: &[u8]) -> Ended<(StatusCode, Raw)> {
        let stored = decode(line).map_err(Fail::from).and_then(|(kind, fields)| {
            let id = text(fields.get("id")).to_owned();
            if !fields.contains_key("id") {
                let message = "The resource of an import line needs an id.";
                return Err(invalid("required", message).into());
            }
            let key = Key {
                datastore: &self.datastore,
                kind,
                id: &id,
            };
            let before = store::load(self.tx, &key)?;
            let after = store::write(self.tx, &key, &before, Some(fields), self.now)?;
            Ok((answer(kind, &id, &after), before.body.is_some()))
        });
        match stored {
            Ok((answer, true)) => Ok((StatusCode::OK, answer)),
            Ok((answer, false)) => Ok((StatusCode::CREATED, answer)),
            Err(Fail::Refused(refusal)) => Ok((refusal.status, refusal.outcome())),
            Err(Fail::Full) => failed(format!(
                "The data store would hold more than the {RESOURCES} resource ids the simulator keeps."
            )),
            Err(Fail::Failure(failure)) => Err(failure.into()),
        }
    }
}

fn object<const N: usize>(members: [(&str, Raw); N]) -> Raw {
    Raw::Object(
        members
            .into_iter()
            .map(|(name, value)| (name.into(), value))
            .collect(),
    )
}
fn string(text: impl Into<String>) -> Raw {
    Raw::String(text.into())
}
fn count(number: usize) -> Raw {
    Raw::Number(number.to_string())
}
fn encoded(value: &Raw) -> Ended<Vec<u8>> {
    encode(value).map_err(|_| internal().into())
}

fn answer(kind: &str, id: &str, stored: &Stored) -> Raw {
    object([
        ("resourceType", string(kind)),
        ("id", string(id)),
        (
            "meta",
            object([("versionId", string(stored.version.to_string()))]),
        ),
    ])
}

/// What an import has read and stored so far.
#[derive(Default)]
struct Progress {
    files: usize,
    imported: usize,
    refused: usize,
    scanned_bytes: usize,
    imported_bytes: usize,
}

impl Progress {
    fn resources(&self) -> usize {
        self.imported + self.refused
    }

    /// The members of `manifest.json`.
    fn manifest(&self, job: &Job<'_, '_>, source: &str) -> Ended<Raw> {
        Ok(object([
            ("inputDataConfig", object([("s3Uri", string(source))])),
            (
                "outputDataConfig",
                object([
                    ("s3Uri", string(job.uri(""))),
                    ("encryptionKeyID", string(&job.key)),
                ]),
            ),
            (
                "successOutput",
                object([("successOutputS3Uri", string(job.uri("SUCCESS/")))]),
            ),
            (
                "failureOutput",
                object([("failureOutputS3Uri", string(job.uri("FAILURE/")))]),
            ),
            ("numberOfScannedFiles", count(self.files)),
            ("numberOfFilesImported", count(self.files)),
            ("sizeOfScannedFilesInMB", megabytes(self.scanned_bytes)?),
            (
                "sizeOfDataImportedSuccessfullyInMB",
                megabytes(self.imported_bytes)?,
            ),
            ("numberOfResourcesScanned", count(self.resources())),
            (
                "numberOfResourcesImportedSuccessfully",
                count(self.imported),
            ),
            ("numberOfResourcesWithCustomerError", count(self.refused)),
            ("numberOfResourcesWithServerError", count(0)),
        ]))
    }

    /// The JobProgressReport.
    fn report(&self) -> Ended<Raw> {
        Ok(object([
            ("TotalNumberOfScannedFiles", count(self.files)),
            ("TotalNumberOfImportedFiles", count(self.files)),
            (
                "TotalSizeOfScannedFilesInMB",
                megabytes(self.scanned_bytes)?,
            ),
            ("TotalNumberOfResourcesScanned", count(self.resources())),
            ("TotalNumberOfResourcesImported", count(self.imported)),
            (
                "TotalNumberOfResourcesWithCustomerError",
                count(self.refused),
            ),
            ("TotalNumberOfFilesReadWithCustomerError", count(0)),
        ]))
    }
}

fn megabytes(bytes: usize) -> Ended<Raw> {
    Canonical::Float(bytes as f64 / MEGABYTE)
        .stored()
        .map_err(|_| internal().into())
}

/// Store each NDJSON line under its own id, as an update does, and write the
/// result files and `manifest.json`.
fn read(job: &Job<'_, '_>, document: &mut Fields) -> Ended<&'static str> {
    let source = text(lookup_path(job.input, "InputDataConfig.S3Uri"));
    let (bucket, prefix) = location(source);
    job.local(bucket)?;
    if !(job.allowed)("s3:ListBucket", &format!("arn:aws:s3:::{bucket}")) {
        return failed("The data access role lacks s3:ListBucket on the input bucket.");
    }
    let objects = job.platform.objects(job.tx, bucket, prefix, FILES)?;
    if objects.len() > FILES {
        return failed(format!(
            "The input holds more than the {FILES} objects one import reads in the simulator."
        ));
    }
    let mut progress = Progress::default();
    for (key, data) in &objects {
        if key.ends_with('/') {
            continue;
        }
        if !(job.allowed)("s3:GetObject", &format!("arn:aws:s3:::{bucket}/{key}")) {
            return failed("The data access role lacks s3:GetObject on an input object.");
        }
        progress.files += 1;
        progress.scanned_bytes += data.len();
        let (mut stored, mut refused) = (Vec::new(), Vec::new());
        for (number, line) in (1..).zip(data.split_inclusive(|byte| *byte == b'\n')) {
            let line = trimmed(line);
            if line.is_empty() {
                continue;
            }
            if progress.resources() == RESOURCES {
                return failed(format!(
                    "The input holds more than the {RESOURCES} resources one import reads in the simulator."
                ));
            }
            let (status, answer) = job.line(line)?;
            let results = if status.as_u16() < 300 {
                progress.imported += 1;
                progress.imported_bytes += line.len();
                &mut stored
            } else {
                progress.refused += 1;
                &mut refused
            };
            let record = object([
                ("lineId", count(number)),
                (
                    "UpdateResourceResponse",
                    object([
                        ("jsonBlob", answer),
                        ("statusCode", count(status.as_u16().into())),
                    ]),
                ),
            ]);
            results.extend(encoded(&record)?);
            results.push(b'\n');
        }
        // The result file has the name of the input file.
        let name = &key[prefix.rfind('/').map_or(0, |slash| slash + 1)..];
        for (folder, results) in [("SUCCESS/", stored), ("FAILURE/", refused)] {
            if !results.is_empty() {
                job.put(&format!("{folder}{name}"), "application/x-ndjson", &results)?;
            }
        }
    }
    if progress.files == 0 {
        return failed("The input location holds no object.");
    }
    let manifest = encoded(&progress.manifest(job, source)?)?;
    job.put("manifest.json", "application/json", &manifest)?;
    let mut output = Fields::from([("S3Uri".to_owned(), string(job.uri("")))]);
    let key = lookup_path(job.input, "JobOutputDataConfig.S3Configuration.KmsKeyId");
    if let Some(key) = key {
        output.insert("KmsKeyId".into(), key.clone());
    }
    document.insert(
        "JobOutputDataConfig".into(),
        object([("S3Configuration", Raw::Object(output))]),
    );
    document.insert("JobProgressReport".into(), progress.report()?);
    Ok(if progress.refused > 0 {
        "COMPLETED_WITH_ERRORS"
    } else {
        "COMPLETED"
    })
}

/// A line that is not text is refused later, so only its ASCII space counts.
fn trimmed(line: &[u8]) -> &[u8] {
    std::str::from_utf8(line).map_or_else(|_| line.trim_ascii(), |line| line.trim().as_bytes())
}

/// Write the current resources by type, one per line.
fn write(job: &Job<'_, '_>, _: &mut Fields) -> Ended<&'static str> {
    for kind in search::types() {
        let mut files = vec![Vec::new()];
        store::each(job.tx, &job.datastore, kind, |_, body| {
            let last = files.len() - 1;
            if files[last].len() + body.len() >= CHUNK {
                files.push(Vec::new());
            }
            if let Some(file) = files.last_mut() {
                file.extend(body.into_bytes());
                file.push(b'\n');
            }
            true
        })?;
        for (i, data) in files
            .iter()
            .enumerate()
            .filter(|(_, data)| !data.is_empty())
        {
            let name = format!("{kind}/{kind}-{i}.ndjson");
            job.put(&name, "application/x-ndjson", data)?;
        }
    }
    Ok("COMPLETED")
}

impl From<Stop> for Error {
    fn from(stop: Stop) -> Self {
        match stop {
            Stop::Failed(_) => internal().into(),
            Stop::Error(failure) => failure.into(),
        }
    }
}
