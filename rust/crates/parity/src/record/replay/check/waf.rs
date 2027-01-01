//! Management requests only. Recorded LockTokens and lock_token columns are
//! salted markers. Keep candidate UUIDs in memory, scoped to their ACL, and
//! replay even an obsolete version verbatim for optimistic-lock conflicts.
use super::*;
use crate::record::redact;

#[derive(Default)]
pub(in super::super) struct Tracker {
    pub(in super::super) team: String,
    acls: BTreeMap<String, Acl>,
    locks: Pairs,
}

struct Acl {
    owner: String,
    name: String,
    mapped: String,
    current: String,
    versions: Vec<String>,
    document: Option<String>,
}

fn uuid(v: &str) -> bool {
    UUID.is_match(v)
        && v.as_bytes()[14] == b'4'
        && matches!(v.as_bytes()[19], b'8' | b'9' | b'a' | b'b')
}

fn field<'a>(v: &'a Value, key: &str) -> Result<&'a str> {
    v[key].as_str().context("missing WAF string")
}

fn arn(name: &str, id: &str) -> String {
    format!("arn:aws:wafv2:us-east-1:000000000000:regional/webacl/{name}/{id}")
}

impl Tracker {
    pub(in super::super) fn active(&self) -> bool {
        !self.locks.forward.is_empty()
    }

    pub(in super::super) fn rebind(&self, op: &str, body: &str) -> Result<String> {
        if !matches!(op, "wafv2:UpdateWebACL" | "wafv2:DeleteWebACL") {
            return Ok(body.into());
        }
        let obj: Value = serde_json::from_str(body)?;
        let marker = field(&obj, "LockToken")?;
        let id = field(&obj, "Id")?;
        ensure!(
            self.acls.values().any(|a| a.owner == self.team
                && a.mapped == id
                && a.versions.iter().any(|s| s == marker)),
            "unknown ACL version"
        );
        let value = self
            .locks
            .forward
            .get(marker)
            .context("unbound ACL version")?;
        let old = format!(r#""{marker}""#);
        ensure!(body.matches(&old).count() == 1, "ambiguous ACL version");
        Ok(body.replacen(&old, &format!(r#""{value}""#), 1))
    }

    fn issue(&mut self, ids: &Pairs, key: &str, a: &Value, b: &Value) -> Result<String> {
        let old = field(a, key)?;
        let new = field(b, key)?;
        ensure!(
            MARK.is_match(old)
                && uuid(new)
                && !ids.reverse.contains_key(new)
                && !self.locks.forward.contains_key(old)
                && self.locks.link(old, new),
            "invalid or reused WAF lock"
        );
        Ok(old.into())
    }

    fn acl(&self, id: &str) -> Result<&Acl> {
        self.acls
            .get(id)
            .filter(|a| a.owner == self.team)
            .context("ACL outside team")
    }

    fn summary(&self, s: &Value) -> Result<()> {
        let id = field(s, "Id")?;
        let acl = self.acl(id)?;
        ensure!(
            field(s, "Name")? == acl.name
                && field(s, "ARN")? == arn(&acl.name, id)
                && field(s, "LockToken")? == acl.current,
            "inconsistent WAF summary"
        );
        Ok(())
    }

    pub(super) fn compare(
        &mut self,
        ids: &mut Pairs,
        action: &str,
        input: &[u8],
        left: &[u8],
        right: &[u8],
    ) -> Result<()> {
        let input: Value = serde_json::from_slice(input)?;
        let a: Value = serde_json::from_slice(left)?;
        let b: Value = serde_json::from_slice(right)?;
        match action {
            "CreateWebACL" => {
                let (x, y) = (&a["Summary"], &b["Summary"]);
                let (id, new) = (field(x, "Id")?, field(y, "Id")?);
                ensure!(
                    uuid(id)
                        && uuid(new)
                        && !ids.forward.contains_key(id)
                        && !self.locks.reverse.contains_key(new)
                        && ids.link(id, new),
                    "invalid WAF ID"
                );
                let token = self.issue(ids, "LockToken", x, y)?;
                self.acls.insert(
                    id.into(),
                    Acl {
                        owner: self.team.clone(),
                        name: field(&input, "Name")?.into(),
                        mapped: new.into(),
                        current: token.clone(),
                        versions: vec![token],
                        document: None,
                    },
                );
                self.summary(x)?;
            }
            "UpdateWebACL" | "DeleteWebACL" => {
                let id = field(&input, "Id")?;
                ensure!(
                    self.acl(id)?.current == field(&input, "LockToken")?,
                    "accepted stale WAF lock"
                );
                if action == "UpdateWebACL" {
                    let token = self.issue(ids, "NextLockToken", &a, &b)?;
                    let acl = self.acls.get_mut(id).context("missing ACL")?;
                    acl.versions.push(token.clone());
                    acl.current = token;
                    acl.document = None;
                } else {
                    self.acls.remove(id);
                }
            }
            "ListWebACLs" => {
                for item in a["WebACLs"].as_array().context("missing ACLs")? {
                    self.summary(item)?;
                }
            }
            "GetWebACL" | "GetWebACLForResource" if a.get("WebACL").is_some() => {
                let w = &a["WebACL"];
                let id = field(w, "Id")?;
                let acl = self.acl(id)?;
                ensure!(
                    field(w, "Name")? == acl.name && field(w, "ARN")? == arn(&acl.name, id),
                    "wrong ACL identity"
                );
                if action == "GetWebACL" {
                    ensure!(
                        field(&input, "Id")? == id && field(&a, "LockToken")? == acl.current,
                        "wrong ACL version"
                    );
                }
                let fields: BTreeMap<String, &RawValue> = serde_json::from_slice(left)?;
                let doc = fields["WebACL"].get();
                let acl = self.acls.get_mut(id).context("missing ACL")?;
                ensure!(
                    acl.document.get_or_insert_with(|| doc.into()).as_str() == doc,
                    "ACL document changed without update"
                );
            }
            _ => {}
        }
        let mut expected = std::str::from_utf8(left)?.to_owned();
        // Restrict substitutions to canonical identity fields. A description,
        // rule name, metric or tag containing an ID must remain byte-exact.
        for (id, acl) in &self.acls {
            if acl.owner != self.team {
                continue;
            }
            let rewrite = |value: &str, key: &str, from: &str, to: &str| {
                value.replace(
                    &format!(r#""{key}":"{from}""#),
                    &format!(r#""{key}":"{to}""#),
                )
            };
            expected = rewrite(&expected, "Id", id, &acl.mapped);
            for key in ["ARN", "ResourceARN"] {
                expected = rewrite(
                    &expected,
                    key,
                    &arn(&acl.name, id),
                    &arn(&acl.name, &acl.mapped),
                );
            }
        }
        if action == "ListResourcesForWebACL" {
            for (api, mapped) in &ids.forward {
                if super::super::gateway::id(api) {
                    expected = expected.replace(
                        &format!("/restapis/{api}/stages/"),
                        &format!("/restapis/{mapped}/stages/"),
                    );
                }
            }
        }
        for (old, new) in &self.locks.forward {
            for key in ["LockToken", "NextLockToken"] {
                expected = expected.replace(
                    &format!(r#""{key}":"{old}""#),
                    &format!(r#""{key}":"{new}""#),
                );
            }
        }
        ensure!(expected.as_bytes() == right, "WAF wire mismatch");
        Ok(())
    }
}

impl Tracker {
    fn saved(
        &self,
        ids: &Pairs,
        table: &str,
        cols: &[String],
        a: &[Value],
        b: &[Value],
    ) -> Result<()> {
        let mut row = a.to_vec();
        let read = |i: usize| field(a.get(i).context("missing WAF column")?, "text");
        ensure!(read(0)? == "us-east-1", "unexpected WAF region");
        match table {
            "aws_wafv2_acls" => {
                ensure!(
                    cols == ["region", "id", "name", "document", "lock_token"],
                    "unexpected ACL schema"
                );
                let id = read(1)?;
                let acl = self.acl(id)?;
                let doc = read(3)?;
                ensure!(
                    acl.name == read(2)?
                        && acl.document.as_deref() == Some(doc)
                        && read(4)? == acl.current,
                    "stored ACL disagrees with GetWebACL"
                );
                let new = self
                    .locks
                    .forward
                    .get(&acl.current)
                    .context("unbound stored version")?;
                row[1] = json!({"text":acl.mapped});
                row[3] = json!({"text":doc.replace(id,&acl.mapped)});
                row[4] = json!({"text":redact::marker(new.as_bytes())});
            }
            "aws_wafv2_tags" => {
                ensure!(
                    cols == ["region", "acl_id", "key", "value"],
                    "unexpected WAF tags schema"
                );
                row[1] = json!({"text":self.acl(read(1)?)?.mapped});
            }
            "aws_wafv2_associations" => {
                ensure!(
                    cols == ["region", "resource_arn", "acl_id", "api_id", "stage_name"],
                    "unexpected WAF association schema"
                );
                let api = read(3)?;
                let stage = read(4)?;
                let resource =
                    |v: &str| format!("arn:aws:apigateway:us-east-1::/restapis/{v}/stages/{stage}");
                ensure!(
                    resource(api) == read(1)? && super::super::gateway::id(api),
                    "invalid saved WAF stage ARN"
                );
                let new = ids.forward.get(api).context("unbound API Gateway stage")?;
                row[1] = json!({"text":resource(new)});
                row[2] = json!({"text":self.acl(read(2)?)?.mapped});
                row[3] = json!({"text":new});
            }
            _ => anyhow::bail!("unexpected management-only WAF state"),
        }
        ensure!(row == b, "different WAF columns");
        Ok(())
    }
}

impl Check<'_> {
    pub(in super::super) fn waf_row(
        &mut self,
        table: &str,
        cols: &[String],
        path: &str,
        a: &[Value],
        b: &[Value],
    ) -> Result<()> {
        if self.waf.saved(&self.ids, table, cols, a, b).is_err() {
            self.diff(path)
        } else if a != b {
            self.note("wafv2-binding", path)
        }
        Ok(())
    }
}

#[test]
fn revisions_are_bound_to_one_acl_and_persist_across_readback() -> Result<()> {
    let mut waf = Tracker::default();
    let mut ids = Pairs::default();
    let uuid = |n| format!("00000000-0000-4000-8000-{n:012}");
    let (id, mapped) = (uuid(1), uuid(2));
    let (old, next) = (redact::marker(b"first"), redact::marker(b"second"));
    let doc = |id: &str| json!({"Name":"practice","Id":id,"ARN":arn("practice",id)});
    let summary = |id: &str, lock: &str| {
        let mut s = doc(id);
        s["LockToken"] = json!(lock);
        json!({"Summary":s}).to_string()
    };
    waf.compare(
        &mut ids,
        "CreateWebACL",
        br#"{"Name":"practice"}"#,
        summary(&id, &old).as_bytes(),
        summary(&mapped, &uuid(3)).as_bytes(),
    )?;
    let req = |id: &str, lock: &str| json!({"Id":id,"LockToken":lock}).to_string();
    let update = |lock: &str| json!({"NextLockToken":lock}).to_string();
    let initial = req(&id, &old);
    assert!(
        waf.compare(
            &mut ids,
            "UpdateWebACL",
            initial.as_bytes(),
            update(&next).as_bytes(),
            update(&uuid(3)).as_bytes()
        )
        .is_err()
    );
    waf.compare(
        &mut ids,
        "UpdateWebACL",
        initial.as_bytes(),
        update(&next).as_bytes(),
        update(&uuid(4)).as_bytes(),
    )?;
    // Replaying a stale request must retain its original token.
    assert_eq!(
        waf.rebind("wafv2:UpdateWebACL", &req(&mapped, &old))?,
        req(&mapped, &uuid(3))
    );
    assert!(
        waf.compare(&mut ids, "DeleteWebACL", initial.as_bytes(), b"{}", b"{}")
            .is_err()
    );
    let reply = |id: &str, lock: &str| json!({"WebACL":doc(id),"LockToken":lock}).to_string();
    waf.compare(
        &mut ids,
        "GetWebACL",
        initial.as_bytes(),
        reply(&id, &next).as_bytes(),
        reply(&mapped, &uuid(4)).as_bytes(),
    )?;
    let cols = ["region", "id", "name", "document", "lock_token"].map(String::from);
    let row = |id: &str, lock: &str| {
        ["us-east-1", id, "practice", &doc(id).to_string(), lock].map(|v| json!({"text":v}))
    };
    let a = row(&id, &next);
    let b = row(&mapped, &redact::marker(uuid(4).as_bytes()));
    waf.saved(&ids, "aws_wafv2_acls", &cols, &a, &b)?;
    assert!(
        waf.saved(
            &ids,
            "aws_wafv2_acls",
            &cols,
            &a,
            &row(&mapped, &redact::marker(uuid(3).as_bytes()))
        )
        .is_err()
    );
    waf.team = "other".into();
    assert!(
        waf.rebind("wafv2:DeleteWebACL", &req(&mapped, &next))
            .is_err()
    );
    assert!(waf.saved(&ids, "aws_wafv2_acls", &cols, &a, &b).is_err());
    Ok(())
}
