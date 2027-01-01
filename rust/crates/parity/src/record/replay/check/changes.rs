//! Route 53 stamps a change once. Retain the original timestamp strings:
//! a nanosecond can be smaller than an f64 clock tick.
use super::{BTreeMap, Context, Pairs, Result, Value, date, ensure};

#[derive(Default)]
pub(in super::super) struct Changes {
    ids: Pairs,
    submitted: BTreeMap<String, (String, String)>,
}

#[derive(serde::Deserialize)]
struct Receipt {
    #[serde(rename = "ID")]
    id: String,
    #[serde(rename = "SubmittedAt")]
    time: String,
}

impl Receipt {
    fn xml(raw: &str) -> Result<Self> {
        // CreateHostedZone also contains a hosted zone Id before ChangeInfo.
        let (_, tail) = raw
            .split_once("<ChangeInfo>")
            .context("missing ChangeInfo")?;
        let (info, end) = tail
            .split_once("</ChangeInfo>")
            .context("unfinished ChangeInfo")?;
        ensure!(!end.contains("<ChangeInfo>"), "duplicate ChangeInfo");
        let field = |name: &str| -> Result<String> {
            let open = format!("<{name}>");
            let (_, v) = info.split_once(&open).context("missing receipt field")?;
            let (value, rest) = v
                .split_once(&format!("</{name}>"))
                .context("unfinished receipt field")?;
            ensure!(
                !value.contains('<') && !rest.contains(&open),
                "ambiguous receipt field"
            );
            Ok(value.into())
        };
        Ok(Self {
            id: field("Id")?,
            time: field("SubmittedAt")?,
        })
    }

    fn saved(row: &[Value]) -> Result<Self> {
        let id = row[0]["text"].as_str().context("expected change key")?;
        let saved: Self = serde_json::from_str(
            row[1]["text"]
                .as_str()
                .context("expected change document")?,
        )?;
        ensure!(
            saved.id.strip_prefix("/change/") == Some(id),
            "change key differs from receipt"
        );
        Ok(saved)
    }
}

impl Changes {
    fn matches(&self, a: &Receipt, b: &Receipt) -> bool {
        self.ids.forward.get(&a.id) == Some(&b.id)
            && self
                .submitted
                .get(&a.id)
                .is_some_and(|(x, y)| x == &a.time && y == &b.time)
    }

    pub(super) fn xml(&mut self, op: &str, target: &str, x: &str, y: &str) -> Result<bool> {
        let (a, b) = (Receipt::xml(x)?, Receipt::xml(y)?);
        if op == "route53:GetChange" {
            let path = target.split('?').next().unwrap_or_default();
            return Ok(path.ends_with(&a.id) && self.matches(&a, &b));
        }
        let valid = |id: &str| {
            id.strip_prefix("/change/C").is_some_and(|suffix| {
                suffix.len() == 30
                    && suffix
                        .bytes()
                        .all(|c| c.is_ascii_hexdigit() && !c.is_ascii_lowercase())
            })
        };
        if !valid(&a.id)
            || !valid(&b.id)
            || self.submitted.contains_key(&a.id)
            || !self.ids.link(&a.id, &b.id)
        {
            return Ok(false);
        }
        date(&a.time)?;
        date(&b.time)?;
        self.submitted.insert(a.id, (a.time, b.time));
        Ok(true)
    }

    pub(in super::super) fn saved(&self, x: &[Value], y: &[Value]) -> Result<bool> {
        Ok(self.matches(&Receipt::saved(x)?, &Receipt::saved(y)?))
    }
}

#[test]
fn change_clock_survives_restart_and_storage() -> Result<()> {
    use serde_json::json;
    let mut changes = Changes::default();
    let a = format!("C{}", "1".repeat(30));
    let b = format!("C{}", "2".repeat(30));
    let stamp = "2026-12-29T18:12:27.698761704Z";
    let other = "2026-12-29T18:14:27.698761705Z";
    let xml = |id: &str, t: &str| {
        format!(
            "<HostedZone><Id>/hostedzone/Z1</Id></HostedZone><ChangeInfo><Id>/change/{id}</Id><SubmittedAt>{t}</SubmittedAt></ChangeInfo>"
        )
    };
    let row = |id: &str, t: &str| {
        [
            json!({"text":id}),
            json!({"text":json!({"ID":format!("/change/{id}"),"SubmittedAt":t}).to_string()}),
        ]
    };
    let read = "route53:GetChange";
    let path = format!("/2013-04-01/change/{a}");
    let (x, y) = (xml(&a, stamp), xml(&b, other));
    assert!(!changes.xml(read, &path, &x, &y)?);
    assert!(changes.xml("route53:CreateHostedZone", "", &x, &y)?);
    assert!(changes.xml(read, &path, &x, &y)?);
    assert!(changes.saved(&row(&a, stamp), &row(&b, other))?);
    let drift = other.replace("705Z", "706Z");
    assert!(!changes.xml(read, &path, &x, &xml(&b, &drift))?);
    assert!(!changes.xml(read, &path, &y, &x)?);
    assert!(!changes.saved(&row(&a, stamp), &row(&b, &drift))?);
    assert!(!changes.saved(&row(&a, &stamp.replace("704Z", "703Z")), &row(&b, other))?);
    assert!(!changes.saved(&row(&a, stamp), &row(&a, stamp))?);
    assert!(!changes.xml("route53:DeleteHostedZone", "", &x, &y)?);
    Ok(())
}
