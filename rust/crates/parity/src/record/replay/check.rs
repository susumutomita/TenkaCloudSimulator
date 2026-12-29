//! Keep a bijection across exchanges and restarts, scoped to one fixture.
//! A difference contains paths only. Neither side's values are diagnostics.
mod changes;
mod cloudformation;
mod ec2;
mod lambda;
mod monitoring;
mod rest;
mod routing;
mod ssm;
mod waf;
use std::collections::BTreeMap;
use std::sync::LazyLock;

use anyhow::{Context, Result, ensure};
use base64::prelude::*;
use regex::Regex;
use serde_json::{Value, json, value::RawValue};
use time::{
    OffsetDateTime,
    format_description::well_known::{Rfc2822, Rfc3339},
};

use super::super::{
    http::{Exchange, Reply},
    redact::{Bytes, Payload},
};
use super::{Report, Sdk, request::header};

#[derive(Default)]
struct Pairs {
    forward: BTreeMap<String, String>,
    reverse: BTreeMap<String, String>,
}

impl Pairs {
    fn link(&mut self, x: &str, y: &str) -> bool {
        if let Some(mapped) = self.forward.get(x) {
            return mapped == y;
        }
        if self.reverse.contains_key(y) {
            return false;
        }
        self.forward.insert(x.to_owned(), y.to_owned());
        self.reverse.insert(y.to_owned(), x.to_owned());
        true
    }
}

// The same e2e can spend different amounts of time starting a second team
// or opening a database. Compare ordering and offsets to the actual HTTP
// Date samples, not elapsed wall time since the very first request.
#[derive(Default)]
struct Timeline {
    dates: Vec<(f64, f64)>,
    fields: BTreeMap<String, Vec<(f64, f64)>>,
}

impl Timeline {
    fn observe(&mut self, a: f64, b: f64) -> bool {
        if self.dates.last().is_some_and(|&(x, y)| a < x || b < y) {
            return false;
        }
        self.dates.push((a, b));
        true
    }

    fn compatible(&mut self, key: &str, a: f64, b: f64) -> bool {
        if !a.is_finite()
            || !b.is_finite()
            || !self
                .dates
                .iter()
                .any(|(x, y)| ((a - x) - (b - y)).abs() <= 2.0)
        {
            return false;
        }
        let series = self.fields.entry(key.to_owned()).or_default();
        if series
            .iter()
            .any(|&(x, y)| (a < x && b > y) || (a > x && b < y))
        {
            return false;
        }
        series.push((a, b));
        true
    }
}

pub(super) struct Check<'a> {
    pub sdk: &'a mut Sdk,
    pub report: Report,
    pub fault: bool,
    pub(super) ssm: Option<ssm::Tracker>,
    pub sqs: super::sqs::Tracker,
    ids: Pairs,
    rest: rest::Rest,
    simpledb_ids: Pairs,
    initiated: Pairs,
    masks: Pairs,
    stacks: cloudformation::Stacks,
    pub(super) ec2: ec2::Storage,
    pub(super) lambda: lambda::Tracker,
    pub(super) waf: waf::Tracker,
    pub(super) changes: changes::Changes,
    registration: Option<(f64, f64)>,
    elb_created: BTreeMap<String, (String, String)>,
    tokens: Pairs,
    clock: Timeline,
    pub(super) observations: monitoring::Observations,
}

static UUID: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$").unwrap());
static HEX: LazyLock<Regex> = LazyLock::new(|| Regex::new("^[0-9a-f]{32}$").unwrap());
static MARK: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^\[redacted:[a-f0-9]{64}\]$").unwrap());
static XML: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"<(Id|Marker|RequestId|CreateDate|SubmittedAt|LastModified|VersionId|RoleId|InstanceProfileId)>([^<]*)<").unwrap()
});

static IAM_POLICY: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"<(RequestId|PolicyId|CreateDate|UpdateDate)>([^<]*)<").unwrap());
static IAM_USER: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"<(RequestId|UserId|AccessKeyId|SecretAccessKey|CreateDate)>([^<]*)<").unwrap()
});
static ASSUME_ROLE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"<(AssumedRoleId|Expiration|AccessKeyId|SecretAccessKey|SessionToken)>([^<]*)<")
        .unwrap()
});
static IAM_KEY_SHAPE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"<AccessKeyId>SIMK[A-F0-9]{16}</AccessKeyId>.*<SecretAccessKey>[a-f0-9]{40}</SecretAccessKey>").unwrap()
});
static STS_SHAPE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"<AccessKeyId>TCSIMASIA[a-f0-9]{32}</AccessKeyId><SecretAccessKey>[a-f0-9]{64}</SecretAccessKey><SessionToken>[a-f0-9]{64}</SessionToken>").unwrap()
});
static SDB_ID: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"<ResponseMetadata><RequestId>([a-f0-9]{32})</RequestId></ResponseMetadata>")
        .unwrap()
});
static SDB_TIME: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"<Timestamp>([1-9][0-9]{0,11})</Timestamp></DomainMetadataResult>").unwrap()
});

static MULTIPART: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"<(RequestId|LastModified|UploadId|Initiated)>([^<]*)<").unwrap());
static INITIATED: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{9}Z$").unwrap()
});

fn iam_id(value: &str, prefix: &str) -> bool {
    value.strip_prefix(prefix).is_some_and(|r| {
        r.len() == 16
            && r.bytes()
                .all(|c| c.is_ascii_hexdigit() && !c.is_ascii_lowercase())
    })
}

pub(super) fn date(value: &str) -> Result<f64> {
    let ts = if let Some(s) = value.strip_suffix(" GMT") {
        OffsetDateTime::parse(&format!("{s} +0000"), &Rfc2822)?
    } else {
        OffsetDateTime::parse(value, &Rfc3339)?
    };
    Ok(ts.unix_timestamp() as f64 + f64::from(ts.nanosecond()) / 1e9)
}

fn plain(v: &Bytes) -> Result<Vec<u8>> {
    Ok(match v {
        Bytes::Text(s) => s.as_bytes().to_vec(),
        Bytes::Binary { base64 } => BASE64_STANDARD.decode(base64)?,
    })
}

impl<'a> Check<'a> {
    pub fn new(sdk: &'a mut Sdk) -> Self {
        Self {
            sdk,
            report: Report::default(),
            fault: false,
            ssm: None,
            sqs: Default::default(),
            ids: Pairs::default(),
            rest: rest::Rest::default(),
            simpledb_ids: Pairs::default(),
            initiated: Pairs::default(),
            masks: Pairs::default(),
            stacks: cloudformation::Stacks::default(),
            ec2: ec2::Storage::default(),
            lambda: lambda::Tracker::default(),
            waf: waf::Tracker::default(),
            changes: changes::Changes::default(),
            registration: None,
            elb_created: BTreeMap::new(),
            tokens: Pairs::default(),
            clock: Timeline::default(),
            observations: monitoring::Observations::default(),
        }
    }

    pub fn operator(&mut self, e: &Exchange, token: &str) -> Result<()> {
        ensure!(
            e.method == "GET" && e.target == "/_simulator/health" && e.status == 200,
            "missing operator readiness request"
        );
        self.sqs.sns.sequence = 0;
        let marker = header(e, "x-simulator-token")?.context("operator marker")?;
        ensure!(
            MARK.is_match(marker) && !token.is_empty() && self.tokens.link(marker, token),
            "operator identity changed"
        );
        Ok(())
    }

    pub fn token(&self, marker: &str) -> Result<&str> {
        self.tokens
            .forward
            .get(marker)
            .map(String::as_str)
            .context("unknown synthetic principal")
    }

    pub fn matches_metadata_id(&self, marker: &str, id: &str) -> bool {
        self.masks.forward.get(marker).is_some_and(|mapped| {
            iam_id(id, "SIMK") && *mapped == super::redact::marker(id.as_bytes())
        })
    }

    pub fn replace(&self, s: &str) -> String {
        let mut result = s.to_owned();
        for (x, y) in &self.ids.forward {
            if result.contains(x) {
                result = result.replace(x, y);
            }
        }
        result
    }

    pub fn diff(&mut self, path: &str) {
        self.report.differences.push(path.to_owned());
    }

    pub fn note(&mut self, rule: &str, path: &str) {
        self.report.normalized.insert(format!("{rule} {path}"));
    }

    fn time(&mut self, path: &str, x: f64, y: f64) {
        if !self
            .clock
            .compatible(path.rsplit('/').next().unwrap_or_default(), x, y)
        {
            self.diff(path);
            return;
        }
        self.note("time", path);
    }

    fn id(&mut self, path: &str, x: &str, y: &str, valid: bool) {
        if !valid || !self.ids.link(x, y) {
            self.diff(path)
        } else {
            self.note("id", path)
        }
    }

    pub fn masked(&mut self, path: &str, x: &str, y: &str) {
        if !MARK.is_match(x) || !MARK.is_match(y) || !self.masks.link(x, y) {
            self.diff(path)
        } else {
            self.note("random", path)
        }
    }

    pub fn number(&mut self, path: &str, x: f64, y: f64) {
        self.time(path, x, y)
    }

    pub fn string(&mut self, path: &str, key: &str, x: &str, y: &str) -> Result<()> {
        if key == "resources"
            && path.contains("/sqlite/aws_cloudtrail_events/")
            && x.contains(r#""ResourceType":"AWS::IAM::AccessKey","ResourceName":"[redacted:"#)
        {
            let mut expected = x.to_owned();
            for (marker, mapped) in &self.masks.forward {
                let field = |id: &str| {
                    format!(r#""ResourceType":"AWS::IAM::AccessKey","ResourceName":"{id}""#)
                };
                expected = expected.replace(&field(marker), &field(mapped));
            }
            if expected == y {
                self.note("random", path);
            } else {
                self.diff(path);
            }
            return Ok(());
        }
        if matches!(key, "UserId" | "PolicyId")
            && path.starts_with("iam:")
            && path.contains("/body/")
        {
            let prefix = if key == "UserId" { "AIDA" } else { "ANPA" };
            let created =
                path.starts_with("iam:CreateUser ") || path.starts_with("iam:CreatePolicy ");
            self.id(
                path,
                x,
                y,
                iam_id(x, prefix)
                    && iam_id(y, prefix)
                    && created != self.ids.forward.contains_key(x),
            );
            return Ok(());
        }
        if key == "UploadId" && path.starts_with("s3:CreateMultipartUpload ") {
            self.id(
                path,
                x,
                y,
                HEX.is_match(x) && HEX.is_match(y) && !self.ids.forward.contains_key(x),
            );
            return Ok(());
        }
        if (key == "Initiated" && path.starts_with("s3:ListMultipartUploads "))
            || (key == "initiated" && path.contains("/sqlite/aws_s3_uploads/"))
        {
            if !INITIATED.is_match(x) || !INITIATED.is_match(y) || !self.initiated.link(x, y) {
                self.diff(path);
            } else {
                self.time(path, date(x)?, date(y)?);
            }
            return Ok(());
        }
        if let Some(existing) = self.ids.forward.get(x) {
            if existing != y {
                self.diff(path)
            } else {
                self.note("id", path)
            }
            return Ok(());
        }
        if x == y && key != "Date" {
            return Ok(());
        }
        match key {
            "UpdateDate" if path.starts_with("iam:") && path.contains("/body/") => {
                self.time(path, date(x)?, date(y)?)
            }
            "updated" if path.contains("/sqlite/aws_iam_managed_policies/") => {
                self.time(path, date(x)?, date(y)?)
            }
            "Expiration" if path.starts_with("sts:AssumeRole ") => {
                self.time(path, date(x)?, date(y)?)
            }
            "CreationTime" if super::request::workgroup_time(path) => {
                self.time(path, date(x)?, date(y)?)
            }
            "Date" | "Last-Modified" | "LastModified" | "CreateDate" | "SubmittedAt"
            | "ExpiresAt" | "eventTime" | "created" | "modified" | "CreatedAt" | "IssuedAt"
            | "ImportedAt" | "NotBefore" | "NotAfter" | "RevokedAt" | "LastStateChangeAt" => {
                let (a, b) = (date(x)?, date(y)?);
                if key == "Date"
                    && (!x.ends_with(" GMT") || !y.ends_with(" GMT") || !self.clock.observe(a, b))
                {
                    self.diff(path);
                    return Ok(());
                }
                self.time(path, a, b);
            }
            "Marker" => {
                // IAM encodes the role generation along with the logical page.
                // The other marker members must be byte-for-byte identical.
                let expected = String::from_utf8(BASE64_URL_SAFE_NO_PAD.decode(x)?)?;
                let candidate = String::from_utf8(BASE64_URL_SAFE_NO_PAD.decode(y)?)?;
                self.id(path, x, y, self.replace(&expected) == candidate);
            }
            "TableId" | "VersionId" | "x-amz-version-id" | "table_id" | "version" => {
                self.id(path, x, y, HEX.is_match(x) && HEX.is_match(y));
            }
            "eventID" | "event_id" | "requestID" => {
                self.id(path, x, y, UUID.is_match(x) && UUID.is_match(y))
            }
            "x-amzn-requestid" | "x-amz-request-id" | "RequestId" => {
                let shape = |v: &str| {
                    if UUID.is_match(v) {
                        return Some(1);
                    }
                    let base32 = |s: &str| {
                        s.bytes()
                            .all(|c| c.is_ascii_uppercase() || matches!(c, b'2'..=b'7'))
                    };
                    if v.len() == 16 && base32(v) {
                        return Some(2);
                    }
                    if v.strip_prefix("iam-local-")
                        .is_some_and(|r| r.len() == 26 && base32(r))
                    {
                        return Some(3);
                    }
                    None
                };
                self.id(path, x, y, shape(x).is_some() && shape(x) == shape(y));
            }
            "RoleId" | "InstanceProfileId" | "profile_id" | "role_id" => {
                let prefix = if matches!(key, "RoleId" | "role_id") {
                    "AROA"
                } else {
                    "AIPA"
                };
                self.id(path, x, y, iam_id(x, prefix) && iam_id(y, prefix));
            }
            "CertificateArn"
            | "CertificateAuthorityArn"
            | "Arn"
            | "arn"
            | "ca_arn"
            | "Id"
            | "Location" => {
                let (Some((a, u)), Some((b, v))) = (x.rsplit_once('/'), y.rsplit_once('/')) else {
                    self.diff(path);
                    return Ok(());
                };
                let zone = |v: &str| {
                    v.len() == 31
                        && (v.starts_with('Z') || v.starts_with('C'))
                        && v[1..]
                            .bytes()
                            .all(|c| c.is_ascii_hexdigit() && !c.is_ascii_lowercase())
                };
                let shape = (zone(u) && zone(v) && u[..1] == v[..1])
                    || (UUID.is_match(u) && UUID.is_match(v))
                    || (HEX.is_match(u) && HEX.is_match(v));
                self.id(path, u, v, self.replace(a) == b && shape);
            }
            "Serial" => {
                let (a, b) = (x.replace(':', ""), y.replace(':', ""));
                let valid = |s: &str| {
                    s.len() >= 28 && s.len() <= 32 && s.bytes().all(|c| c.is_ascii_hexdigit())
                };
                self.id(
                    path,
                    &a,
                    &b,
                    valid(&a)
                        && valid(&b)
                        && x.split(':').all(|v| v.len() == 2)
                        && y.split(':').all(|v| v.len() == 2),
                );
            }
            "Certificate" | "CertificateChain" | "Csr" | "chain" => {
                self.crypto(path, key == "Csr", x.as_bytes(), y.as_bytes())?;
            }
            _ if MARK.is_match(x) => self.masked(path, x, y),
            _ if self.replace(x) == y => self.note("id", path),
            _ => self.diff(path),
        }
        Ok(())
    }

    pub fn crypto(&mut self, path: &str, csr: bool, x: &[u8], y: &[u8]) -> Result<()> {
        let (a, b) = (BASE64_STANDARD.encode(x), BASE64_STANDARD.encode(y));
        let mut first = self
            .sdk
            .call(json!({"action":"shape","csr":csr,"data":a}))?;
        let mut second = self
            .sdk
            .call(json!({"action":"shape","csr":csr,"data":b}))?;
        if !csr {
            for (left, right) in first
                .as_array_mut()
                .context("certificates")?
                .iter_mut()
                .zip(second.as_array_mut().context("certificates")?)
            {
                let (sx, sy) = (left["serial"].take(), right["serial"].take());
                if sx != sy {
                    let a = sx.as_str().context("serial")?.trim_start_matches("0x");
                    let b = sy.as_str().context("serial")?.trim_start_matches("0x");
                    self.id(path, a, b, a.len() >= 26 && b.len() >= 26);
                }
                let (tx, ty) = (left["before"].take(), right["before"].take());
                self.time(
                    path,
                    tx.as_f64().context("notBefore")?,
                    ty.as_f64().context("notBefore")?,
                );
            }
        }
        if first != second || !self.ids.link(&a, &b) {
            self.diff(path)
        } else {
            self.note("crypto", path)
        }
        Ok(())
    }

    pub fn json(&mut self, path: &str, key: &str, x: &RawValue, y: &RawValue) -> Result<()> {
        let (x, y) = (x.get(), y.get());
        if x == y {
            return Ok(());
        }
        match (x.as_bytes()[0], y.as_bytes()[0]) {
            (b'{', b'{') => {
                let a: BTreeMap<String, &RawValue> = serde_json::from_str(x)?;
                let mut b: BTreeMap<String, &RawValue> = serde_json::from_str(y)?;
                for (k, v) in a {
                    let field = format!("{path}/{k}");
                    if let Some(w) = b.remove(&k) {
                        self.json(&field, &k, v, w)?
                    } else {
                        self.diff(&field)
                    }
                }
                for k in b.keys() {
                    self.diff(&format!("{path}/{k}"));
                }
            }
            (b'[', b'[') => {
                let a: Vec<&RawValue> = serde_json::from_str(x)?;
                let b: Vec<&RawValue> = serde_json::from_str(y)?;
                if a.len() != b.len() {
                    self.diff(&format!("{path}/length"));
                }
                for (i, (left, right)) in a.into_iter().zip(b).enumerate() {
                    self.json(&format!("{path}/{i}"), key, left, right)?
                }
            }
            (b'"', b'"') => self.string(
                path,
                key,
                &serde_json::from_str::<String>(x)?,
                &serde_json::from_str::<String>(y)?,
            )?,
            _ if super::request::workgroup_time(path)
                || matches!(
                    key,
                    "CreationDateTime"
                        | "LastModifiedDate"
                        | "CreatedAt"
                        | "NotBefore"
                        | "NotAfter"
                        | "IssuedAt"
                        | "ImportedAt"
                        | "RevokedAt"
                        | "LastStateChangeAt"
                        | "SubmittedAt"
                ) =>
            {
                self.time(path, x.parse()?, y.parse()?);
            }
            _ => self.diff(path),
        }
        Ok(())
    }

    fn simpledb(&mut self, path: &str, x: &str, y: &str, metadata: bool) -> Result<()> {
        let (Some(a), Some(b)) = (SDB_ID.captures(x), SDB_ID.captures(y)) else {
            self.diff(&format!("{path}/RequestId"));
            return Ok(());
        };
        // These IDs never occur as references. Do not substitute them into
        // later user attributes, persistent state or signed Query bodies.
        let id_path = format!("{path}/RequestId");
        if a[1].bytes().all(|c| c == b'0')
            || b[1].bytes().all(|c| c == b'0')
            || self.simpledb_ids.forward.contains_key(&a[1])
            || !self.simpledb_ids.link(&a[1], &b[1])
        {
            self.diff(&id_path);
        } else {
            self.note("id", &id_path);
        }
        // No normalization of attribute data, error messages or any other timestamps.
        let x = SDB_ID.replace(x, "<ResponseMetadata/>");
        let y = SDB_ID.replace(y, "<ResponseMetadata/>");
        if metadata {
            let (Some(a), Some(b)) = (SDB_TIME.captures(&x), SDB_TIME.captures(&y)) else {
                self.diff(&format!("{path}/Timestamp"));
                return Ok(());
            };
            let (tx, ty) = (a[1].parse::<f64>()?, b[1].parse::<f64>()?);
            let key = format!("{path}/Timestamp");
            if self
                .clock
                .dates
                .last()
                .is_some_and(|&(dx, dy)| (dx - tx).abs() <= 1.0 && (dy - ty).abs() <= 1.0)
            {
                self.time(&key, tx, ty);
            } else {
                self.diff(&key)
            }
            if SDB_TIME.replace(&x, "") != SDB_TIME.replace(&y, "") {
                self.diff(path)
            }
        } else if x != y {
            self.diff(path)
        }
        Ok(())
    }

    fn xml(&mut self, path: &str, x: &str, y: &str) -> Result<()> {
        let fields = if path.starts_with("s3:CreateMultipartUpload ")
            || path.starts_with("s3:ListMultipartUploads ")
            || path.starts_with("s3:ListParts ")
        {
            &*MULTIPART
        } else if path.starts_with("sts:AssumeRole ") {
            &*ASSUME_ROLE
        } else if matches!(
            path.split_whitespace().next(),
            Some("iam:CreateUser" | "iam:ListUsers" | "iam:CreateAccessKey" | "iam:ListAccessKeys")
        ) {
            &*IAM_USER
        } else if matches!(
            path.split_whitespace().next(),
            Some("iam:CreatePolicy" | "iam:GetPolicy" | "iam:ListPolicies")
        ) {
            &*IAM_POLICY
        } else {
            &*XML
        };
        if fields.replace_all(x, "<$1><") != fields.replace_all(y, "<$1><") {
            self.diff(path);
        }
        for (a, b) in fields.captures_iter(x).zip(fields.captures_iter(y)) {
            self.string(&format!("{path}/{}", &a[1]), &a[1], &a[2], &b[2])?;
        }
        Ok(())
    }

    pub fn response(&mut self, e: &Exchange, reply: &Reply, op: &str, ctx: &str) -> Result<()> {
        if e.status != reply.status {
            self.diff(&format!("{ctx}/status ({} vs {})", e.status, reply.status));
        }
        let expected = plain(&e.response.body)?;
        let actual = &reply.raw.body;
        let headers = |list: &[(String, Bytes)]| -> Result<BTreeMap<String, Vec<Vec<u8>>>> {
            let mut map = BTreeMap::<String, Vec<Vec<u8>>>::new();
            for (k, v) in list {
                map.entry(k.to_ascii_lowercase())
                    .or_default()
                    .push(plain(v)?);
            }
            Ok(map)
        };
        if headers(&e.response.trailers)? != headers(&reply.raw.trailers)? {
            self.diff(&format!("{ctx}/trailers"))
        }
        let dates_before = self.clock.dates.len();
        let mut right = headers(&reply.headers)?;
        for (k, left) in headers(&e.response.headers)? {
            let path = format!("{ctx}/headers/{k}");
            let Some(values) = right.remove(&k) else {
                self.diff(&path);
                continue;
            };
            if left == values && k != "date" {
                continue;
            }
            if left.len() != 1 || values.len() != 1 {
                self.diff(&path);
                continue;
            }
            let (a, b) = (
                std::str::from_utf8(&left[0])?,
                std::str::from_utf8(&values[0])?,
            );
            let field = match k.as_str() {
                "date" => "Date",
                "last-modified" => "Last-Modified",
                "location" => "Location",
                "content-length"
                    if e.method != "HEAD"
                        && b.parse::<usize>()? == actual.len()
                        && (a.parse::<usize>()?
                            == e.response.body_bytes.unwrap_or(expected.len())
                            || (e.response.body_bytes.is_none()
                                && op == "acm:ExportCertificate"))
                        && actual != &expected =>
                {
                    // Content-Length is checked on both sides. Any size
                    // change still requires a matching body under the four rules.
                    self.note("derived from body", &path);
                    continue;
                }
                _ => &k,
            };
            self.string(&path, field, a, b)?;
        }
        for k in right.keys() {
            self.diff(&format!("{ctx}/headers/{k}"))
        }
        let path = format!("{ctx}/body");
        if reply.status == 200 && e.status == 200 {
            let shape = match op {
                "iam:CreateAccessKey" => Some(&*IAM_KEY_SHAPE),
                "sts:AssumeRole" => Some(&*STS_SHAPE),
                _ => None,
            };
            if let Some(shape) = shape
                && !shape.is_match(std::str::from_utf8(actual)?)
            {
                self.diff(&format!("{path}/credential-shape"));
            }
        }
        if op == "simulator:Access" && reply.status == 200 && e.status == 200 {
            let a: Value = serde_json::from_slice(&expected)?;
            let b: Value = serde_json::from_slice(actual)?;
            let old = a["AccessToken"]
                .as_str()
                .context("missing participant marker")?;
            let new = b["AccessToken"]
                .as_str()
                .context("missing generated participant token")?;
            ensure!(
                MARK.is_match(old) && !new.is_empty() && self.tokens.link(old, new),
                "participant identity changed"
            );
        }
        if matches!(
            op,
            "acm:ExportCertificate" | "acm:GetCertificate" | "acm-pca:GetCertificate"
        ) && reply.status == 200
        {
            let v: Value = serde_json::from_slice(actual)?;
            self.sdk.call(json!({"action":"verify","reply":v}))?;
        }
        if let Some(action) = op.strip_prefix("wafv2:") {
            if e.status == 200 && reply.status == 200 {
                let input = plain(&e.request.body)?;
                if self
                    .waf
                    .compare(&mut self.ids, action, &input, &expected, actual)
                    .is_err()
                {
                    self.diff(&path);
                } else if expected != *actual {
                    self.note("wafv2-binding", &path);
                }
            } else if expected != *actual {
                self.diff(&path);
            }
            return Ok(());
        }
        let policy = Payload::for_target(
            &e.method,
            &e.target,
            header(e, "x-amz-target")?.map(str::as_bytes),
        );
        let actual = plain(&policy.clean(actual)?)?;
        if op.starts_with("sns:") {
            ensure!(
                self.clock.dates.len() == dates_before + 1,
                "missing SNS Date"
            );
            let now = *self.clock.dates.last().context("missing SNS Date")?;
            let body = self.sqs.sns.xml(op, e.status, &expected, &actual, now)?;
            if body.as_bytes() != actual {
                self.diff(&path);
            }
            if body.as_bytes() != expected {
                self.note("SNS generated identifier", &path);
            }
            return Ok(());
        }
        if op.starts_with("sqs:") && e.status == 200 && reply.status == 200 {
            ensure!(
                self.clock.dates.len() == dates_before + 1,
                "missing SQS Date"
            );
            let now = *self.clock.dates.last().context("missing SQS Date")?;
            let body = self.sqs.compare(op, e, &expected, &actual, now)?;
            if body.as_bytes() != actual {
                self.diff(&path);
            }
            if body.as_bytes() != expected {
                self.note("SQS generated fields", &path);
            }
            return Ok(());
        }
        if op.starts_with("simpledb:") {
            if self.clock.dates.len() != dates_before + 1 {
                self.diff(&format!("{ctx}/headers/date"));
            }
            return self.simpledb(
                &path,
                std::str::from_utf8(&expected)?,
                std::str::from_utf8(&actual)?,
                op == "simpledb:DomainMetadata" && e.status == 200,
            );
        }
        if reply.status == e.status && self.ssm.is_some() && op.starts_with("ssm:") {
            return self.ssm_response(&path, op, e, &expected, &actual);
        }
        if reply.status == e.status
            && let Some(action) = op.strip_prefix("apigateway:")
        {
            return self.rest_reply(action, reply.status, &path, &expected, &actual);
        }
        if reply.status == e.status && op.starts_with("cloudformation:") {
            return self.stack_xml(
                &path,
                op,
                e,
                std::str::from_utf8(&expected)?,
                std::str::from_utf8(&actual)?,
            );
        }
        if reply.status == e.status && (200..300).contains(&e.status) && op.starts_with("lambda:") {
            return self.lambda_response(
                &path,
                op,
                std::str::from_utf8(&expected)?,
                std::str::from_utf8(&actual)?,
            );
        }
        if reply.status == e.status
            && (op.starts_with("ec2:") || op.starts_with("elasticloadbalancing:"))
        {
            return self.routing_xml(
                &path,
                op,
                reply.status,
                std::str::from_utf8(&expected)?,
                std::str::from_utf8(&actual)?,
            );
        }
        if reply.status == e.status
            && (200..300).contains(&reply.status)
            && matches!(
                op,
                "route53:CreateHostedZone"
                    | "route53:DeleteHostedZone"
                    | "route53:ChangeResourceRecordSets"
                    | "route53:GetChange"
            )
            && !self.changes.xml(
                op,
                &e.target,
                std::str::from_utf8(&expected)?,
                std::str::from_utf8(&actual)?,
            )?
        {
            self.diff(&format!("{path}/ChangeInfo/SubmittedAt"));
        }
        let expected = if reply.status == 200
            && e.status == 200
            && matches!(
                op,
                "cloudwatch:DescribeAlarms"
                    | "autoscaling-plans:DescribeScalingPlans"
                    | "logs:DescribeLogGroups"
                    | "logs:DescribeLogStreams"
                    | "logs:GetLogEvents"
            ) {
            self.monitoring_reply(
                op,
                &path,
                std::str::from_utf8(&expected)?,
                std::str::from_utf8(&actual)?,
            )?
            .into_bytes()
        } else {
            expected
        };
        if expected == actual {
            return Ok(());
        }
        if matches!(expected.first(), Some(b'{' | b'['))
            && matches!(actual.first(), Some(b'{' | b'['))
        {
            self.json(
                &path,
                "",
                serde_json::from_slice(&expected)?,
                serde_json::from_slice(&actual)?,
            )?;
        } else if expected.starts_with(b"<") && actual.starts_with(b"<") {
            self.xml(
                &path,
                std::str::from_utf8(&expected)?,
                std::str::from_utf8(&actual)?,
            )?;
        } else {
            self.diff(&path)
        }
        Ok(())
    }
}

#[test]
fn iam_identifiers_and_masked_fields_are_operation_specific() {
    let id = "SIMK0123456789ABCDEF";
    assert!(iam_id(id, "SIMK"));
    assert!(!iam_id(id, "ANPA"));
    assert!(!iam_id("SIMK0123456789abcdef", "SIMK"));
    assert!(!iam_id("SIMK0123456789ABCDE", "SIMK"));
    let sample = "<AccessKeyId>SIMK0123456789ABCDEF</AccessKeyId><SecretAccessKey>0123456789012345678901234567890123456789</SecretAccessKey>";
    assert!(IAM_KEY_SHAPE.is_match(sample));
    assert!(!STS_SHAPE.is_match(sample));
    assert!(!IAM_KEY_SHAPE.is_match(&sample.replace("SIMK", "AIDA")));
    let body =
        "<AssumedRoleId>role:session</AssumedRoleId><Arn>role</Arn><RequestId>fixed</RequestId>";
    assert_eq!(
        ASSUME_ROLE.replace_all(body, "<$1><"),
        "<AssumedRoleId></AssumedRoleId><Arn>role</Arn><RequestId>fixed</RequestId>"
    );
}

#[test]
fn generated_values_cannot_collapse_or_change_across_restarts() {
    let mut p = Pairs::default();
    assert!(p.link("first", "a"));
    assert!(p.link("second", "b"));
    assert!(p.link("first", "a"));
    assert!(!p.link("first", "c"));
    assert!(!p.link("third", "a"));
}

#[test]
fn compare_timestamps_on_the_observed_clocks() -> Result<()> {
    // The fixture import is valid through 2126. Converting the entire
    // nanosecond count to f64 first made a whole second compare as earlier.
    assert_eq!(date("2126-12-05T00:49:29Z")?, 4_952_105_369.0);
    let mut clock = Timeline::default();
    assert!(clock.observe(1_000., 2_000.));
    assert!(clock.observe(1_001., 2_015.));
    assert!(clock.compatible("CreatedAt", 1_000.1, 2_000.1));
    assert!(clock.compatible("CreatedAt", 1_001.1, 2_015.5));
    assert!(!clock.compatible("CreatedAt", 1_000.2, 2_000.0));
    assert!(!clock.observe(1_002., 2_012.));
    assert!(!clock.compatible("ExpiresAt", 1_900., 3_000.));
    Ok(())
}
