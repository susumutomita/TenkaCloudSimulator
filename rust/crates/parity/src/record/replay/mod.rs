//! Replay the recorder's lifecycle on new per-team databases. A record never
//! supplies an executable, an output filename, an SQL statement or a destination.
mod check;
mod cloudformation;
mod fixture;
mod gateway;
mod iam;
mod lambda;
mod models;
mod request;
mod sqs;
mod ssm;
mod state;

use std::collections::{BTreeMap, BTreeSet};
use std::ffi::OsString;
use std::fs::{self, File};
use std::io::{BufRead, BufReader};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};

use anyhow::{Context, Result, ensure};
use rustix::process::{Pid, Signal, kill_process};
use serde::{Deserialize, Serialize};
use signal_hook::consts::{SIGHUP, SIGINT, SIGTERM};
use tempfile::TempDir;

use super::{http::Exchange, redact};
use crate::simulator::Process;
use check::Check;
use fixture::Sdk;

const CASES: &[(&str, &str)] = &[
    ("s3", "s3_read_if_match"),
    ("ssm", "ssm_batch_delete"),
    ("iam", "iam_instance_profiles"),
    ("dynamodb", "dynamodb"),
    ("acm", "aws_catalog_fixtures"),
];

#[derive(Deserialize)]
struct Index {
    version: u32,
    launches: Vec<String>,
}

#[derive(Deserialize)]
struct Launch {
    start_ns: u64,
    stop_ns: u64,
    listening: bool,
    exit_code: Option<i32>,
    state: String,
    token_file: String,
    flags: Vec<String>,
    requests: usize,
    not_recorded: Vec<String>,
}

struct Plan {
    dir: PathBuf,
    launch: Launch,
    exchanges: Vec<Exchange>,
}

fn read(dir: &Path) -> Result<Vec<Plan>> {
    let idx: Index = serde_json::from_reader(File::open(dir.join("index.json"))?)?;
    ensure!(
        idx.version == 1 && !idx.launches.is_empty(),
        "unsupported or empty index"
    );
    let mut plans = Vec::new();
    for (i, name) in idx.launches.iter().enumerate() {
        ensure!(*name == format!("{:06}", i + 1), "unexpected launch number");
        let dir = dir.join(name);
        let launch: Launch = serde_json::from_reader(File::open(dir.join("launch.json"))?)?;
        ensure!(
            launch.listening && launch.exit_code == Some(0) && launch.not_recorded.is_empty(),
            "launch {name} is not a complete HTTP and SQLite recording"
        );
        let mut flags = launch.flags.clone();
        flags.sort();
        ensure!(
            flags == ["listen", "state", "token-file"],
            "unsupported launch flags in {name}"
        );
        ensure!(
            launch.start_ns < launch.stop_ns && launch.requests > 0,
            "empty or invalid launch {name}"
        );
        let mut exchanges = vec![];
        let mut last = launch.start_ns;
        for line in BufReader::new(File::open(dir.join("http.jsonl"))?).lines() {
            let e: Exchange = serde_json::from_str(&line?).context("invalid exchange")?;
            ensure!(
                e.order >= last && e.order <= launch.stop_ns,
                "request outside launch {name}"
            );
            last = e.order;
            exchanges.push(e);
        }
        ensure!(
            exchanges.len() == launch.requests && dir.join("state.jsonl").is_file(),
            "incomplete launch {name}"
        );
        plans.push(Plan {
            dir,
            launch,
            exchanges,
        });
    }
    Ok(plans)
}

struct Live {
    process: Process,
    port: u16,
    db: PathBuf,
    last_operation: String,
    sts_operator: Option<String>,
}

impl Live {
    fn start(
        binary: &Path,
        root: &Path,
        db: PathBuf,
        operator: &Path,
        cancel: &AtomicBool,
    ) -> Result<Self> {
        let log = tempfile::NamedTempFile::new_in(root)?;
        let mut process = Process(
            Command::new(binary)
                .current_dir(root)
                .args(["--listen", "127.0.0.1:0", "--state"])
                .arg(&db)
                .arg("--token-file")
                .arg(operator)
                .stdin(Stdio::null())
                .stdout(log.reopen()?)
                .spawn()?,
        );
        let port = process.wait_for(cancel, |child| {
            ensure!(child.try_wait()?.is_none(), "child exited before readiness");
            let text = fs::read_to_string(log.path())?;
            let url = text
                .split_inclusive('\n')
                .filter_map(|line| line.strip_suffix('\n'))
                .find_map(|s| s.strip_prefix("AWS simulation endpoint http://127.0.0.1:"));
            Ok(url.map(str::parse::<u16>).transpose()?)
        })?;
        Ok(Self {
            process,
            port,
            db,
            last_operation: String::new(),
            sts_operator: None,
        })
    }

    fn stop(
        mut self,
        plan: &Plan,
        root: &Path,
        cancel: &AtomicBool,
        check: &mut Check,
    ) -> Result<()> {
        kill_process(Pid::from_child(&self.process.0), Signal::TERM)?;
        self.process.finish(cancel)?;
        let actual = root.join("snapshot.jsonl");
        super::state::snapshot(&self.db, &actual)?;
        state::compare(
            &plan.dir.join("state.jsonl"),
            &actual,
            &self.last_operation,
            check,
        )?;
        fs::remove_file(actual)?;
        Ok(())
    }
}

#[derive(Default, Serialize)]
struct Counts {
    success: usize,
    failure: usize,
}

#[derive(Default, Serialize)]
struct Report {
    operations: BTreeMap<String, Counts>,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    model_cases: BTreeMap<String, u16>,
    normalized: BTreeSet<String>,
    differences: Vec<String>,
    launches: usize,
    exchanges: usize,
    handoffs: usize,
    state_rows: usize,
    #[serde(skip_serializing_if = "BTreeSet::is_empty")]
    observed_optional: BTreeSet<String>,
    supplemental_iam_requests: usize,
}

impl Report {
    fn inventory(&mut self, services: &[&str]) -> Result<()> {
        let lists: BTreeMap<String, Vec<String>> =
            serde_json::from_str(include_str!("../../../../../parity/inventory.json"))?;
        self.observed_optional
            .retain(|name| lists["db.optional"].contains(name));
        for category in ["aws.native.ops", "aws.catalog.ops"] {
            for item in &lists[category] {
                if let Some((service, _)) = item.split_once(':')
                    && services.contains(&service)
                {
                    self.operations.entry(item.clone()).or_default();
                }
            }
        }
        Ok(())
    }
}

enum Event {
    Start,
    Call(usize),
    Stop,
}

fn replay(
    records: &Path,
    reference: Option<&Path>,
    binary: &Path,
    resume: Option<&Path>,
    sdk: &mut Sdk,
    cancel: &AtomicBool,
    suite: &str,
) -> Result<Report> {
    let plans = read(records)?;
    let mut events = vec![];
    for (i, plan) in plans.iter().enumerate() {
        events.push((plan.launch.start_ns, i, Event::Start));
        for (j, e) in plan.exchanges.iter().enumerate() {
            events.push((e.order, i, Event::Call(j)));
        }
        events.push((plan.launch.stop_ns, i, Event::Stop));
    }
    events.sort_by_key(|v| v.0);
    let scratch = TempDir::new()?;
    let root = scratch.path();
    let mut live = BTreeMap::new();
    let mut databases = BTreeMap::new();
    let mut tokens = BTreeMap::new();
    // Gather the unordered reference set before any simulated clock starts.
    let mut tags = None;
    if let Some(original) = reference {
        'plans: for plan in &plans {
            for e in &plan.exchanges {
                if e.status == 501 && iam::applies(e, &request::operation(e)?) {
                    tags = Some(
                        iam::reference(original, plan, e, sdk, cancel)
                            .context("IAM tag reference")?,
                    );
                    break 'plans;
                }
            }
        }
    }
    let mut check = Check::new(sdk);
    if suite == "ssm_native" {
        check.ssm = Some(Default::default());
    }
    let mut services = BTreeSet::new();
    for (_, i, event) in events {
        ensure!(!cancel.load(Ordering::Relaxed), "replay interrupted");
        let plan = &plans[i];
        check.observations.select(&plan.launch.state);
        check.lambda.team.clone_from(&plan.launch.state);
        check.waf.team.clone_from(&plan.launch.state);
        match event {
            Event::Start => {
                let id = &plan.launch.state;
                let reopening = databases.contains_key(id);
                let db = databases
                    .entry(id)
                    .or_insert_with(|| root.join(format!("state{i}.db")))
                    .clone();
                ensure!(
                    !live.values().any(|v: &Live| v.db == db),
                    "concurrent writers on one recording"
                );
                let executable = if let Some(next) = resume
                    && reopening
                {
                    ensure!(db.is_file(), "missing handoff database");
                    check.report.handoffs += 1;
                    next
                } else {
                    binary
                };
                let operator = tokens
                    .entry(&plan.launch.token_file)
                    .or_insert_with(|| root.join(format!("operator{i}")));
                // Capture local IDs, receipt handles and exact timestamps before
                // the next binary can run its startup checks or migrations.
                let queues = (reopening && services.contains("sqs"))
                    .then(|| sqs::Restart::read(&db))
                    .transpose()?;
                let mut server = Live::start(executable, root, db, operator, cancel)?;
                if let Some(before) = queues {
                    before.verify(&server.db)?;
                }
                // Only the synthetic token created by this invocation is used.
                let secret = fs::read_to_string(operator)?;
                check.operator(&plan.exchanges[0], secret.trim())?;
                // Only compare's embedded IAM fixture signs native STS calls.
                // Never offer operator signing to a supplied replay.
                if suite == "iam_lifecycle" {
                    server.sts_operator = Some(secret.trim().to_owned());
                }
                live.insert(i, server);
                check.report.launches += 1;
            }
            Event::Call(j) => {
                let server = live.get_mut(&i).context("call outside launch")?;
                let e = &plan.exchanges[j];
                let op = request::operation(e)?;
                let ctx = format!("{op} launch {} request {}", i + 1, j + 1);
                let before = check.report.differences.len();
                let reply = if let Some(reference) = &tags
                    && iam::applies(e, &op)
                {
                    iam::verify(server, e, &mut check, cancel, reference, &ctx)
                } else {
                    request::send(server, e, &op, &mut check)
                }
                .with_context(|| ctx.clone())?;
                check
                    .response(e, &reply, &op, &ctx)
                    .with_context(|| ctx.clone())?;
                server.last_operation = op.clone();
                if let Some((service, _)) = op.split_once(':') {
                    services.insert(service.to_string());
                }
                let counts = check.report.operations.entry(op).or_default();
                if check.report.differences.len() == before {
                    if e.status < 400 {
                        counts.success += 1;
                    } else {
                        counts.failure += 1;
                    }
                }
                check.report.exchanges += 1;
            }
            Event::Stop => live
                .remove(&i)
                .context("stop outside launch")?
                .stop(plan, root, cancel, &mut check)?,
        }
    }
    ensure!(
        resume.is_none() || check.report.handoffs > 0,
        "recording contains no state handoff"
    );
    check
        .report
        .inventory(&services.iter().map(String::as_str).collect::<Vec<_>>())?;
    Ok(check.report)
}

fn init() -> Result<Arc<AtomicBool>> {
    redact::init(format!(
        "{:016x}{:016x}",
        getrandom::u64()?,
        getrandom::u64()?
    ))?;
    let cancel = Arc::new(AtomicBool::new(false));
    for signal in [SIGINT, SIGTERM, SIGHUP] {
        signal_hook::flag::register(signal, cancel.clone())?;
    }
    Ok(cancel)
}

pub(crate) fn run(
    records: &Path,
    binary: &Path,
    resume: Option<&Path>,
    reference: Option<&Path>,
) -> Result<()> {
    let cancel = init()?;
    let mut sdk = Sdk::start()?;
    let report = replay(
        records,
        reference.map(Path::canonicalize).transpose()?.as_deref(),
        &binary.canonicalize()?,
        resume.map(Path::canonicalize).transpose()?.as_deref(),
        &mut sdk,
        &cancel,
        "",
    )?;
    println!("{}", serde_json::to_string_pretty(&report)?);
    ensure!(
        report.differences.is_empty(),
        "{} differences",
        report.differences.len()
    );
    Ok(())
}

// A Go control can be inspected explicitly with status --results FILE.
// It cannot certify a Rust migration by being copied into the results directory.
pub(crate) fn diagnostic(binary: &Path) -> Result<bool> {
    let output = Command::new("go")
        .args(["version", "-m"])
        .arg(binary)
        .output()?;
    Ok(!output.stdout.is_empty())
}

pub(crate) fn revision(binary: &Path) -> Result<String> {
    let info = Command::new("go")
        .args(["version", "-m"])
        .arg(binary)
        .output()?;
    ensure!(info.status.success(), "could not inspect Go build");
    let info = String::from_utf8(info.stdout)?;
    ensure!(
        info.lines()
            .any(|line| line.ends_with("vcs.modified=false")),
        "results require a clean Go build with VCS metadata"
    );
    let sha = info
        .lines()
        .find_map(|line| line.split_once("vcs.revision=").map(|(_, v)| v))
        .context("missing Go revision")?;
    ensure!(
        sha.len() == 40 && sha.bytes().all(|b| b.is_ascii_hexdigit()),
        "invalid Go revision"
    );
    Ok(sha.to_string())
}

pub(crate) fn compare(
    services: &[String],
    left: &Path,
    right: &Path,
    out: Option<&Path>,
    unit: Option<&str>,
    rust_repo: &Path,
) -> Result<()> {
    let cancel = init()?;
    let mut sdk = Sdk::start()?;
    let left = left.canonicalize()?;
    let revision = out
        .map(|path| -> Result<_> {
            ensure!(!path.try_exists()?, "choose a new --out file");
            revision(&left)
        })
        .transpose()?;
    let right = right.canonicalize()?;
    let rust_commit = out
        .map(|_| crate::progress::compared_revision(&right, rust_repo))
        .transpose()?
        .flatten();
    let mut results = BTreeMap::new();
    let mut differences = 0;
    let mut fixtures = Vec::new();
    let mut modeled = Vec::new();
    let mut lists = Vec::new();
    let mut seen = BTreeSet::new();
    if unit == Some("S2-10") {
        ensure!(services == ["wafv2"], "unexpected S2-10 service selection");
        fixtures.push((
            "wafv2",
            vec![
                OsString::from("python3"),
                "-I".into(),
                "-c".into(),
                include_str!("waf_native.py").into(),
            ],
        ));
    }
    if unit == Some("S2-11") {
        ensure!(
            services == ["apigateway"],
            "unexpected S2-11 service selection"
        );
        fixtures.push((
            "apigateway",
            vec![
                OsString::from("python3"),
                "-I".into(),
                "-c".into(),
                include_str!("apigateway.py").into(),
            ],
        ));
    }
    let lambda_labels = tempfile::NamedTempFile::new()?;
    if unit == Some("S2-07") {
        ensure!(services == ["lambda"], "unexpected S2-07 service selection");
        fixtures.push((
            "lambda_native",
            vec![
                OsString::from("python3"),
                "-I".into(),
                "-c".into(),
                include_str!("lambda_native.py").into(),
                lambda_labels.path().as_os_str().to_owned(),
            ],
        ));
    }
    if unit == Some("S2-12") {
        ensure!(services == ["ec2"], "unexpected S2-12 service selection");
        for (name, kind) in [("ec2_network", "network"), ("ec2_block", "block")] {
            fixtures.push((
                name,
                vec![
                    OsString::from("python3"),
                    "-I".into(),
                    "-c".into(),
                    include_str!("ec2.py").into(),
                    kind.into(),
                ],
            ));
        }
    }
    if unit == Some("S2-06") {
        ensure!(
            services.len() == 3
                && ["cloudwatch", "logs", "autoscaling-plans"]
                    .iter()
                    .all(|n| services.iter().any(|s| s == *n)),
            "unexpected S2-06 service selection"
        );
        fixtures.push((
            "monitoring",
            vec![
                OsString::from("python3"),
                "-I".into(),
                "-c".into(),
                include_str!("monitoring.py").into(),
            ],
        ));
    }
    if unit == Some("S2-13") {
        ensure!(
            services.len() == 2
                && ["route53", "elasticloadbalancing"]
                    .iter()
                    .all(|s| services.iter().any(|v| v == *s)),
            "unexpected S2-13 service selection"
        );
        fixtures.push((
            "routing",
            vec![
                OsString::from("python3"),
                "-I".into(),
                "-c".into(),
                include_str!("routing.py").into(),
            ],
        ));
    }
    let stack_labels = tempfile::NamedTempFile::new()?;
    if unit == Some("S2-15") {
        ensure!(
            services == ["cloudformation"],
            "unexpected S2-15 service selection"
        );
        fixtures.push((
            "cloudformation",
            vec![
                OsString::from("python3"),
                "-I".into(),
                "-c".into(),
                include_str!("cloudformation.py").into(),
                stack_labels.path().as_os_str().to_owned(),
            ],
        ));
    }
    for service in services {
        if matches!(
            unit,
            Some("S2-06" | "S2-07" | "S2-10" | "S2-11" | "S2-12" | "S2-13" | "S2-15")
        ) {
            continue;
        }
        let Some(&(_, suite)) = CASES.iter().find(|c| c.0 == service) else {
            ensure!(unit.is_some(), "no fixture for {service}");
            if service == "simpledb" {
                fixtures.push((
                    "simpledb",
                    vec![
                        OsString::from("python3"),
                        "-I".into(),
                        "-c".into(),
                        include_str!("simpledb.py").into(),
                    ],
                ));
            } else if service != "sts" {
                if service == "sns" {
                    fixtures.push((
                        "sns",
                        vec![
                            OsString::from("python3"),
                            "-I".into(),
                            "-c".into(),
                            include_str!("sns.py").into(),
                        ],
                    ));
                }
                if service == "sqs" {
                    fixtures.push((
                        "sqs",
                        vec![
                            OsString::from("python3"),
                            "-I".into(),
                            "-c".into(),
                            include_str!("sqs.py").into(),
                        ],
                    ));
                }
                lists.push(service.clone());
            }
            continue;
        };
        ensure!(seen.insert(service), "duplicate fixture");
        modeled.push(service.clone());
        let mut args = vec![
            OsString::from("python3"),
            format!("test/e2e/{suite}.py").into(),
        ];
        if service == "acm" {
            args.push("acm".into());
        }
        fixtures.push((suite, args));
    }
    let ssm_labels = tempfile::NamedTempFile::new()?;
    if unit == Some("S2-03") {
        ensure!(services == ["ssm"], "unexpected S2-03 service selection");
        fixtures.push((
            "ssm_native",
            vec![
                OsString::from("python3"),
                "-I".into(),
                "-c".into(),
                include_str!("ssm.py").into(),
                ssm_labels.path().as_os_str().to_owned(),
            ],
        ));
    }
    let sdk_labels = tempfile::NamedTempFile::new()?;
    if unit == Some("S2-01") {
        ensure!(
            services == ["iam", "sts"],
            "unexpected S2-01 service selection"
        );
        fixtures.push((
            "iam_lifecycle",
            vec![
                "python3".into(),
                "-I".into(),
                "-c".into(),
                include_str!("iam_lifecycle.py").into(),
                sdk_labels.path().as_os_str().to_owned(),
            ],
        ));
    }
    if unit == Some("S2-02") {
        ensure!(services == ["s3"], "unexpected S2-02 service selection");
        // The standard SDK predates the two default-storage-class operations.
        // Only this additional fixture uses the repository's separate SDK pin.
        let python = std::env::var_os("TENKA_S3_SDK_PYTHON").context(
            "S2-02 requires TENKA_S3_SDK_PYTHON from test/e2e/requirements-s3-default-storage-class.txt",
        )?;
        fixtures.push((
            "s3_lifecycle",
            vec![
                python,
                "-I".into(),
                "-c".into(),
                include_str!("s3_lifecycle.py").into(),
                sdk_labels.path().as_os_str().to_owned(),
            ],
        ));
    }
    let labels = tempfile::NamedTempFile::new()?;
    if !modeled.is_empty() {
        fixtures.push((models::SUITE, models::command(&modeled, labels.path())));
    }
    let routes = tempfile::NamedTempFile::new()?;
    if !lists.is_empty() {
        let inv: crate::Items =
            serde_json::from_str(include_str!("../../../../../parity/inventory.json"))?;
        let ops = inv["aws.catalog.ops"]
            .iter()
            .chain(&inv["aws.native.ops"])
            .filter(|op| {
                op.split_once(':')
                    .is_some_and(|(s, n)| lists.iter().any(|x| x == s) && n.starts_with("List"))
            })
            .collect::<Vec<_>>();
        fixtures.push((
            "list_cases",
            models::command(
                &["--lists".into(), serde_json::to_string(&ops)?],
                routes.path(),
            ),
        ));
    }
    ensure!(!fixtures.is_empty(), "no registered fixtures for unit");
    for (suite, args) in fixtures {
        let scratch = TempDir::new()?;
        let records = scratch.path().join("records");
        let output = Command::new(std::env::current_exe()?)
            .arg("record")
            .arg("--binary")
            .arg(&left)
            .arg("--out")
            .arg(&records)
            .arg("--")
            .args(&args)
            .env("NO_PROXY", "127.0.0.1,localhost,::1")
            .env("no_proxy", "127.0.0.1,localhost,::1")
            .env("SIMULATOR_REPORTS", scratch.path().join("reports"))
            .stdout(Stdio::null())
            .status()?;
        ensure!(output.success(), "recording {suite} failed ({output})");
        if matches!(suite, "monitoring" | "wafv2") {
            verify_two_teams(&read(&records)?, services, suite)?;
        }
        if suite == "apigateway" {
            gateway::verify(&read(&records)?)?;
        }
        if suite == "lambda_native" {
            lambda::verify(lambda_labels.path(), &read(&records)?)?;
        }
        let cases = if suite == models::SUITE {
            models::verify(&modeled, labels.path(), &read(&records)?)?
        } else if suite == "ssm_native" {
            ssm::verify(ssm_labels.path(), &read(&records)?)?;
            BTreeMap::new()
        } else if matches!(suite, "s3_lifecycle" | "iam_lifecycle") {
            models::verify_sdk(sdk_labels.path(), &read(&records)?)?;
            BTreeMap::new()
        } else if suite == "cloudformation" {
            cloudformation::verify(stack_labels.path(), &read(&records)?)?;
            BTreeMap::new()
        } else if suite == "list_cases" {
            request::register_lists(routes.path(), &lists)?;
            BTreeMap::new()
        } else {
            BTreeMap::new()
        };
        let mut trials = BTreeMap::new();
        for (label, binary, resume) in [
            ("right", &right, None),
            ("left_to_right", &left, Some(right.as_path())),
            ("right_to_left", &right, Some(left.as_path())),
        ] {
            let mut report = replay(
                &records,
                Some(&left),
                binary,
                resume,
                &mut sdk,
                &cancel,
                suite,
            )
            .with_context(|| format!("{suite}/{label}"))?;
            report.model_cases = cases.clone();
            if unit.is_some() {
                report.inventory(&services.iter().map(String::as_str).collect::<Vec<_>>())?;
                report.operations.retain(|op, _| {
                    op.split_once(':')
                        .is_some_and(|(s, _)| services.iter().any(|v| v == s))
                });
            }
            differences += report.differences.len();
            eprintln!(
                "{suite}/{label}: {} requests, {} rows, {} differences",
                report.exchanges,
                report.state_rows,
                report.differences.len()
            );
            trials.insert(label, report);
        }
        results.insert(suite, trials);
    }
    println!("{}", serde_json::to_string_pretty(&results)?);
    ensure!(differences == 0, "{differences} differences");
    if let (Some(out), Some(go_commit)) = (out, revision) {
        ensure!(
            rust_commit == crate::progress::compared_revision(&right, rust_repo)?,
            "candidate changed during replay"
        );
        let parent = out
            .parent()
            .filter(|p| !p.as_os_str().is_empty())
            .unwrap_or(Path::new("."));
        let mut file = tempfile::NamedTempFile::new_in(parent)?;
        serde_json::to_writer_pretty(
            &mut file,
            &serde_json::json!({"go_commit":go_commit, "unit":unit, "diagnostic":rust_commit.is_none(), "rust_commit":rust_commit, "fixtures":results}),
        )?;
        file.persist_noclobber(out)?;
    }
    Ok(())
}

// Require the complete inventory on each state separately. A successful
// prerequisite DynamoDB call never counts as a scaling-plan operation.
fn verify_two_teams(plans: &[Plan], services: &[String], suite: &str) -> Result<()> {
    let inv: crate::Items =
        serde_json::from_str(include_str!("../../../../../parity/inventory.json"))?;
    let mut required = inv["aws.native.ops"]
        .iter()
        .filter(|name| {
            name.split_once(':')
                .is_some_and(|(service, _)| services.iter().any(|s| s == service))
        })
        .cloned()
        .collect::<BTreeSet<_>>();
    let waf = suite == "wafv2";
    if waf {
        required.insert("wafv2:GetRateBasedStatementManagedKeys".into());
    }
    ensure!(
        plans.len() == 4 && plans[0].launch.state != plans[1].launch.state && !required.is_empty(),
        "expected two {suite} teams and two restarts"
    );
    for (first, next) in plans[..2].iter().zip(&plans[2..]) {
        ensure!(
            first.launch.state == next.launch.state,
            "{suite} state was not reopened"
        );
        let mut stale = 0;
        let mut ok = BTreeSet::new();
        let mut denied = BTreeSet::new();
        for e in first.exchanges.iter().chain(&next.exchanges) {
            let op = request::operation(e)?;
            if required.contains(&op) {
                match e.status {
                    200 => {
                        ok.insert(op);
                    }
                    400 if waf && op == "wafv2:UpdateWebACL" => stale += 1,
                    403 => {
                        denied.insert(op);
                    }
                    _ => anyhow::bail!("unexpected {suite} status for {op}"),
                }
            }
        }
        ensure!(
            ok == required && denied == required && stale == i32::from(waf),
            "incomplete {suite} success or denial coverage"
        );
    }
    Ok(())
}
