//! S2-12. Bind public fixture idempotency parameters, durable receipts
//! and EBS times. No value from a recording becomes a credential.
use super::{
    routing::{field, millis},
    *,
};
use crate::record::redact::marker;
use sha2::{Digest, Sha256};

#[derive(Default)]
pub(in super::super) struct Storage {
    tokens: Pairs,
    pending: String,
    receipts: BTreeMap<String, (String, String)>,
    times: BTreeMap<(String, String), (String, String)>,
}

impl Storage {
    // The two databases intentionally reuse the same literal ClientTokens.
    // The recorder salts their markers, so enforce a bijection in request order.
    pub(in super::super) fn token(&mut self, op: &str, body: &str) -> Result<String> {
        let mut params = body
            .split('&')
            .filter_map(|s| s.strip_prefix("ClientToken="));
        let token = params.next().context("missing EC2 client token")?;
        ensure!(
            MARK.is_match(token) && params.next().is_none(),
            "invalid client token marker"
        );
        let literal = match op {
            "ec2:CreateVolume" => "parity-volume",
            "ec2:CreateNetworkAcl" => "parity-acl",
            "ec2:CreateRouteTable"
                if self
                    .tokens
                    .reverse
                    .get("parity-table-0")
                    .is_some_and(|v| v != token) =>
            {
                "parity-table-1"
            }
            "ec2:CreateRouteTable" => "parity-table-0",
            _ => anyhow::bail!("unknown client token fixture"),
        };
        ensure!(
            self.tokens.link(token, literal),
            "inconsistent client token"
        );
        self.pending = token.into();
        Ok(body.replace(
            &format!("ClientToken={token}"),
            &format!("ClientToken={literal}"),
        ))
    }
}

// Go stores time.Time with RFC3339Nano while EC2 XML always has
// three fractional digits. Validate the exact storage representation
// before comparing it with the XML for the same resource.
fn stored_millis(raw: &str) -> Result<String> {
    let bare = raw.strip_suffix('Z').context("non-UTC EBS time")?;
    let (second, fraction) = bare.split_once('.').unwrap_or((bare, ""));
    ensure!(
        !bare.ends_with('.')
            && fraction.len() <= 3
            && !fraction.ends_with('0')
            && fraction.bytes().all(|b| b.is_ascii_digit()),
        "noncanonical EBS time"
    );
    let stamp = format!("{second}.{fraction:0<3}Z");
    ensure!(millis(&stamp), "invalid EBS storage time");
    Ok(stamp)
}

fn hashes(row: &[Value], token: &str, vpc: &str) -> bool {
    let hash = |data: &str| BASE64_STANDARD.encode(Sha256::digest(data.as_bytes()));
    let request = format!(r#"{{"VPC":"{vpc}","Tags":{{}}}}"#);
    row[1]["blob"]["base64"] == hash(token) && row[2]["blob"]["base64"] == hash(&request)
}

impl Check<'_> {
    pub(in super::super) fn ec2_receipt(
        &mut self,
        path: &str,
        a: &[Value],
        b: &[Value],
    ) -> Result<()> {
        ensure!(a.len() == 4 && b.len() == 4, "EC2 receipt schema");
        let id = a[3]["text"].as_str().context("missing EC2 receipt ID")?;
        let (token, vpc) = self.ec2.receipts.get(id).context("unknown receipt")?;
        if !hashes(a, token, vpc)
            || !hashes(b, token, &self.replace(vpc))
            || b[3]["text"] != self.replace(id)
            || a[0] != b[0]
        {
            self.diff(path);
        } else {
            self.note("ec2-receipt", path);
        }
        Ok(())
    }

    fn ebs_time(&mut self, path: &str, id: &str, event: &str, x: &str, y: &str) -> Result<()> {
        ensure!(millis(x) && millis(y), "invalid EBS millisecond time");
        let pair = (x.to_owned(), y.to_owned());
        if self
            .ec2
            .times
            .entry((id.into(), event.into()))
            .or_insert_with(|| pair.clone())
            != &pair
        {
            self.diff(path);
        }
        self.time(&format!("{path}/EbsTime"), date(x)?, date(y)?);
        Ok(())
    }

    pub(super) fn ec2_xml(&mut self, path: &str, op: &str, x: &str, y: &str) -> Result<String> {
        if matches!(op, "ec2:CreateRouteTable" | "ec2:CreateNetworkAcl") {
            let tag = if op == "ec2:CreateRouteTable" {
                "routeTableId"
            } else {
                "networkAclId"
            };
            let id = field(x, tag)?;
            let original = field(x, "clientToken")?;
            let literal = self
                .ec2
                .tokens
                .forward
                .get(original)
                .context("unknown EC2 client token")?;
            let actual = marker(literal.as_bytes());
            ensure!(
                original == self.ec2.pending && field(y, "clientToken")? == actual,
                "unexpected client token echo"
            );
            self.ec2
                .receipts
                .insert(id.into(), (literal.clone(), field(x, "vpcId")?.into()));
            return Ok(x.replacen(original, &actual, 1));
        }
        let (key, event, tag) = match op {
            "ec2:CreateVolume" | "ec2:DescribeVolumes" if x.contains("<volumeId>") => {
                ("volumeId", "Created", "createTime")
            }
            "ec2:ModifyVolume" => ("volumeId", "Modified", "startTime"),
            "ec2:CreateSnapshot" | "ec2:DescribeSnapshots" if x.contains("<snapshotId>") => {
                ("snapshotId", "Started", "startTime")
            }
            _ => return Ok(x.into()),
        };
        let (a, b) = (field(x, tag)?, field(y, tag)?);
        self.ebs_time(path, field(x, key)?, event, a, b)?;
        // Both snapshot completion and modification end are synchronous.
        let mut mapped = x.replacen(&format!("<{tag}>{a}<"), &format!("<{tag}>{b}<"), 1);
        if tag == "startTime" {
            let end = if event == "Started" {
                "completionTime"
            } else {
                "endTime"
            };
            ensure!(
                field(x, end)? == a && field(y, end)? == b,
                "unexpected EBS completion"
            );
            mapped = mapped.replacen(&format!("<{end}>{a}<"), &format!("<{end}>{b}<"), 1);
        }
        Ok(mapped)
    }

    pub(in super::super) fn ebs_document(
        &mut self,
        path: &str,
        a: &[Value],
        b: &[Value],
    ) -> Result<()> {
        let id = a[1]["text"].as_str().context("missing EBS id")?;
        let actual_id = b[1]["text"].as_str().context("missing EBS id")?;
        require_xml_id(&self.ids, id, actual_id)?;
        let mut expected = self.replace(a[6]["text"].as_str().context("missing EBS document")?);
        let actual = b[6]["text"].as_str().context("missing EBS document")?;
        let x: Value = serde_json::from_str(&expected)?;
        let y: Value = serde_json::from_str(actual)?;
        let fields: &[(&str, &str, &str)] = if id.starts_with("vol-") {
            let token = a[4]["text"].as_str().context("missing volume token")?;
            ensure!(
                self.ec2.tokens.forward.get(token).map(String::as_str) == Some("parity-volume")
                    && b[4]["text"] == marker(b"parity-volume"),
                "volume token changed"
            );
            &[
                ("Created", "Created", "/Created"),
                ("Modified", "At", "/Modified/At"),
            ]
        } else {
            &[
                ("Started", "Started", "/Started"),
                ("Started", "Completed", "/Completed"),
            ]
        };
        for &(event, field, pointer) in fields {
            let old = x
                .pointer(pointer)
                .and_then(Value::as_str)
                .context("missing timestamp")?;
            let new = y
                .pointer(pointer)
                .and_then(Value::as_str)
                .context("missing timestamp")?;
            self.ebs_time(path, id, event, &stored_millis(old)?, &stored_millis(new)?)?;
            expected = expected.replacen(
                &format!(r#""{field}":"{old}""#),
                &format!(r#""{field}":"{new}""#),
                1,
            );
        }
        if expected != actual {
            self.diff(path);
        }
        Ok(())
    }
}

#[test]
fn replay_tokens_are_stable_across_teams() -> Result<()> {
    let mut store = Storage::default();
    for _ in 0..2 {
        for n in 0..2 {
            let body = format!("ClientToken=[redacted:{}]", n.to_string().repeat(64));
            assert_eq!(
                store.token("ec2:CreateRouteTable", &body)?,
                format!("ClientToken=parity-table-{n}")
            );
            assert!(store.token("ec2:CreateVolume", &body).is_err());
        }
    }
    assert!(store.token("ec2:CreateVolume", "ClientToken=user").is_err());
    Ok(())
}

#[test]
fn persisted_millis_are_canonical() -> Result<()> {
    assert_eq!(
        stored_millis("2026-01-01T00:00:00Z")?,
        "2026-01-01T00:00:00.000Z"
    );
    assert_eq!(
        stored_millis("2026-01-01T00:00:00.12Z")?,
        "2026-01-01T00:00:00.120Z"
    );
    assert!(stored_millis("2026-01-01T00:00:00.120Z").is_err());
    assert!(stored_millis("2026-01-01T00:00:00.1234Z").is_err());
    Ok(())
}

#[test]
fn receipt_requires_matching_request_and_token() {
    let digest =
        |v: &str| json!({"blob":{"base64":BASE64_STANDARD.encode(Sha256::digest(v.as_bytes()))}});
    let row = [
        Value::Null,
        digest("parity-acl"),
        digest(r#"{"VPC":"vpc-1234567890abcdef0","Tags":{}}"#),
        Value::Null,
    ];
    assert!(hashes(&row, "parity-acl", "vpc-1234567890abcdef0"));
    assert!(!hashes(&row, "parity-table-0", "vpc-1234567890abcdef0"));
    assert!(!hashes(&row, "parity-acl", "vpc-1234567890abcdef1"));
}

// Do not infer a new mapping from a stored row, even when its ID happens
// to be identical to the source side. The API established the binding.
fn require_xml_id(ids: &Pairs, source: &str, candidate: &str) -> Result<()> {
    ensure!(
        ids.forward.get(source).map(String::as_str) == Some(candidate),
        "EBS row id does not match XML"
    );
    Ok(())
}

#[test]
fn stored_snapshot_must_follow_xml_binding() {
    let mut ids = Pairs::default();
    let left = "snap-00000000000000001";
    let right = "snap-00000000000000002";
    assert!(require_xml_id(&ids, left, left).is_err());
    assert!(ids.link(left, right));
    assert!(require_xml_id(&ids, left, left).is_err());
    assert!(require_xml_id(&ids, left, right).is_ok());
}
