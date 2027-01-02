//! iam_query.go iterates an unordered map of unsupported fields. For this
//! particular two-field negative fixture it reports the first one. Compare
//! the complete observed set on both executables, not a wildcard message.
//! No other operation (and in particular no successful write) is repeated.
use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::Path;
use std::sync::atomic::AtomicBool;

use anyhow::{Context, Result, bail, ensure};
use rustix::process::{Pid, Signal, kill_process};

use super::super::http::{Exchange, Reply};
use super::{Check, Live, Plan, Sdk, check, request};

const TAGS: &str = "Action=CreateInstanceProfile&Version=2010-05-08&InstanceProfileName=Tagged&Tags.member.1.Key=x&Tags.member.1.Value=y";

pub(super) fn applies(e: &Exchange, op: &str) -> bool {
    op == "iam:CreateInstanceProfile"
        && e.method == "POST"
        && e.target == "/"
        && e.status == 501
        && request::text(&e.request.body).ok() == Some(TAGS)
}

#[derive(PartialEq)]
struct Error {
    headers: BTreeMap<String, String>,
    body: String,
}

#[derive(Default)]
pub(super) struct Outcomes {
    errors: BTreeMap<&'static str, Error>,
    ids: BTreeSet<String>,
}

impl Outcomes {
    fn add(&mut self, r: &Reply) -> Result<&'static str> {
        ensure!(
            r.status == 501 && r.raw.trailers.is_empty(),
            "unexpected IAM tag response"
        );
        let mut headers = BTreeMap::new();
        for (k, v) in &r.headers {
            ensure!(
                headers
                    .insert(k.to_ascii_lowercase(), request::text(v)?.to_owned())
                    .is_none(),
                "duplicate IAM header"
            );
        }
        check::date(&headers.remove("date").context("missing Date")?)?;
        let id = headers
            .remove("x-amzn-requestid")
            .context("missing IAM request ID")?;
        ensure!(
            id.strip_prefix("iam-local-").is_some_and(|s| s.len() == 26
                && s.bytes()
                    .all(|c| c.is_ascii_uppercase() || matches!(c, b'2'..=b'7')))
                && self.ids.insert(id.clone()),
            "invalid or reused IAM request ID"
        );
        let xml = std::str::from_utf8(&r.raw.body)?;
        let reference = format!("<RequestId>{id}</RequestId>");
        ensure!(
            xml.matches(&reference).count() == 1 && xml.contains("<Code>NotImplemented</Code>"),
            "unexpected IAM error or request ID"
        );
        let body = xml.replace(&reference, "<RequestId/>");
        let field = ["Key", "Value"]
            .into_iter()
            .find(|key| {
                body.contains(&format!(
                    "<Message>Unsupported IAM field: Tags.member.1.{key}</Message>"
                ))
            })
            .context("unexpected IAM tag diagnostic")?;
        let value = Error { headers, body };
        if let Some(existing) = self.errors.get(field) {
            ensure!(
                *existing == value,
                "inconsistent IAM tag response for {field}"
            );
        } else {
            self.errors.insert(field, value);
        }
        Ok(field)
    }
}

fn observe(
    server: &Live,
    e: &Exchange,
    check: &mut Check,
    cancel: &AtomicBool,
) -> Result<(Outcomes, Reply)> {
    let expected = request::text(&e.response.body)?;
    let mut set = Outcomes::default();
    let mut matched = None;
    for _ in 0..256 {
        ensure!(
            !cancel.load(std::sync::atomic::Ordering::Relaxed),
            "interrupted"
        );
        let reply = request::send(server, e, "iam:CreateInstanceProfile", check)?;
        let name = set.add(&reply)?;
        if expected.contains(&format!("Tags.member.1.{name}</Message>")) {
            matched = Some(reply);
        }
        if set.errors.len() == 2 {
            return Ok((set, matched.context("missing recorded IAM diagnostic")?));
        }
    }
    bail!("incomplete IAM tag error set after 256 observations")
}

pub(super) fn reference(
    binary: &Path,
    plan: &Plan,
    e: &Exchange,
    sdk: &mut Sdk,
    cancel: &AtomicBool,
) -> Result<Outcomes> {
    let dir = tempfile::tempdir()?;
    let root = dir.path();
    let operator = root.join("operator");
    let mut server = Live::start(binary, root, root.join("state.db"), &operator, cancel)?;
    let mut check = Check::new(sdk);
    check.operator(&plan.exchanges[0], fs::read_to_string(operator)?.trim())?;
    let (set, _) = observe(&server, e, &mut check, cancel)?;
    kill_process(Pid::from_child(&server.process.0), Signal::TERM)?;
    server.process.finish(cancel)?;
    Ok(set)
}

pub(super) fn verify(
    server: &Live,
    e: &Exchange,
    check: &mut Check,
    cancel: &AtomicBool,
    reference: &Outcomes,
    ctx: &str,
) -> Result<Reply> {
    let (candidate, matched) = observe(server, e, check, cancel)?;
    for (name, expected) in &reference.errors {
        if candidate.errors.get(name) != Some(expected) {
            check.diff(&format!("{ctx}/tag/{name}/headers-or-body"));
        }
    }
    check.report.supplemental_iam_requests += candidate.ids.len() - 1;
    check.note("unordered", &format!("{ctx}/tag/Key,Value"));
    Ok(matched)
}
