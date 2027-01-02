//! Standalone SSM fixture. Bind each resource version to the HTTP Date of
//! its write, then require identical milliseconds in every read and REAL
//! column across restarts. The two teams use distinct names in us-east-1.
use super::*;
use crate::record::replay::request;

type Key = (String, i64);
type Times = (f64, f64);

#[derive(Default)]
pub(in crate::record::replay) struct Tracker {
    writes: BTreeMap<Key, Times>,
    observed: BTreeMap<Key, Times>,
}

static STAMP: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#""(?:CreatedDate|LastModifiedDate)":([0-9]+(?:\.[0-9]{1,3})?)"#).unwrap()
});

fn key(value: &Value) -> Result<Key> {
    let name = value["Name"]
        .as_str()
        .context("missing SSM resource name")?;
    let version = if name.starts_with('/') {
        value["Version"]
            .as_i64()
            .context("missing parameter version")?
    } else {
        value["DocumentVersion"]
            .as_str()
            .context("missing document version")?
            .parse()?
    };
    Ok((name.to_owned(), version))
}

fn keys(op: &str, raw: &str) -> Result<Vec<Key>> {
    let body: Value = serde_json::from_str(raw)?;
    let field = match op {
        "ssm:GetParameter" => return Ok(vec![key(&body["Parameter"])?]),
        "ssm:GetDocument" => return Ok(vec![key(&body)?]),
        "ssm:DescribeDocument" => return Ok(vec![key(&body["Document"])?]),
        "ssm:CreateDocument" | "ssm:UpdateDocument" => {
            return Ok(vec![key(&body["DocumentDescription"])?]);
        }
        "ssm:GetParameters" | "ssm:GetParametersByPath" | "ssm:DescribeParameters" => "Parameters",
        "ssm:ListDocumentVersions" => "DocumentVersions",
        _ => anyhow::bail!("unexpected SSM date field"),
    };
    body[field]
        .as_array()
        .context("SSM list")?
        .iter()
        .map(key)
        .collect()
}

fn stamp(s: &str) -> Result<f64> {
    let date = s.parse::<f64>()?;
    ensure!(
        date.is_finite() && date.to_string() == s,
        "noncanonical SSM date"
    );
    Ok(date)
}

impl Tracker {
    fn write(&mut self, id: Key, dates: Times) -> Result<()> {
        ensure!(
            self.writes.insert(id, dates).is_none(),
            "SSM resource version reused"
        );
        Ok(())
    }

    fn matches(&mut self, id: Key, pair: Times) -> bool {
        let Some(&(a, b)) = self.writes.get(&id) else {
            return false;
        };
        // Date has whole-second resolution. The response may cross the
        // boundary from the millisecond of the write to the next second.
        let close = |value: f64, sec: f64| (sec - 1.0..sec + 1.0).contains(&value);
        close(pair.0, a) && close(pair.1, b) && *self.observed.entry(id).or_insert(pair) == pair
    }

    pub(in crate::record::replay) fn saved(
        &self,
        table: &str,
        columns: &[String],
        a: &[Value],
        b: &[Value],
    ) -> Result<bool> {
        let version = match table {
            "aws_ssm_parameters" => {
                ensure!(
                    columns
                        == [
                            "region",
                            "name",
                            "type",
                            "value",
                            "description",
                            "version",
                            "modified"
                        ],
                    "parameter schema changed"
                );
                5
            }
            "aws_ssm_document_versions" => {
                ensure!(
                    columns == ["region", "name", "version", "content", "created"],
                    "document schema changed"
                );
                2
            }
            _ => anyhow::bail!("unexpected SSM table"),
        };
        let last = columns.len() - 1;
        let id = (
            a[1]["text"].as_str().context("SSM name")?.to_owned(),
            a[version]["integer"].as_i64().context("SSM version")?,
        );
        let Some(&(x, y)) = self.observed.get(&id) else {
            return Ok(false);
        };
        Ok(a[..last] == b[..last]
            && a[0]["text"] == "us-east-1"
            && a[last] == json!({"real":x.to_bits()})
            && b[last] == json!({"real":y.to_bits()}))
    }
}

impl Check<'_> {
    pub(super) fn ssm_response(
        &mut self,
        path: &str,
        op: &str,
        e: &Exchange,
        expected: &[u8],
        actual: &[u8],
    ) -> Result<()> {
        let x = std::str::from_utf8(expected)?;
        let y = std::str::from_utf8(actual)?;
        let date = *self.clock.dates.last().context("missing SSM date")?;
        if e.status == 200 && op == "ssm:PutParameter" {
            let input: Value = serde_json::from_str(request::text(&e.request.body)?)?;
            let mut out: Value = serde_json::from_str(x)?;
            out["Name"] = input["Name"].clone();
            self.ssm
                .as_mut()
                .context("missing tracker")?
                .write(key(&out)?, date)?;
        }
        let left = STAMP.captures_iter(x).collect::<Vec<_>>();
        let right = STAMP.captures_iter(y).collect::<Vec<_>>();
        if left.len() != right.len() {
            self.diff(path);
            return Ok(());
        }
        if left.is_empty() {
            if x != y {
                self.diff(path)
            }
            return Ok(());
        }
        let names = keys(op, x)?;
        ensure!(
            e.status == 200 && names.len() == left.len(),
            "unexpected SSM timestamps"
        );
        let mut normalized = String::new();
        let mut cursor = 0;
        for ((a, b), id) in left.iter().zip(&right).zip(names) {
            let old = a.get(1).context("expected timestamp")?;
            let new = b.get(1).context("actual timestamp")?;
            normalized.push_str(&x[cursor..old.start()]);
            normalized.push_str(new.as_str());
            cursor = old.end();
            let times = (stamp(old.as_str())?, stamp(new.as_str())?);
            let tracker = self.ssm.as_mut().context("missing tracker")?;
            if matches!(op, "ssm:CreateDocument" | "ssm:UpdateDocument") {
                tracker.write(id.clone(), date)?;
            }
            if !tracker.matches(id, times) {
                self.diff(path)
            } else {
                self.time(
                    &format!(
                        "{path}/{}",
                        if a[0].starts_with("\"CreatedDate") {
                            "CreatedDate"
                        } else {
                            "LastModifiedDate"
                        }
                    ),
                    times.0,
                    times.1,
                );
            }
        }
        normalized.push_str(&x[cursor..]);
        if normalized != y {
            self.diff(path)
        }
        Ok(())
    }
}

#[test]
fn exact_version_dates_across_storage_and_readback() -> Result<()> {
    let mut tracker = Tracker::default();
    let id = ("/parity/blue/a".to_owned(), 1);
    let times = (1111.123, 2222.333);
    assert!(!tracker.matches(id.clone(), times));
    tracker.write(id.clone(), (1111., 2222.))?;
    assert!(!tracker.matches(id.clone(), (1111.123, 3333.333)));
    assert!(tracker.matches(id.clone(), times));
    assert!(!tracker.matches(id, (1111.123, 2222.334)));
    let columns = [
        "region",
        "name",
        "type",
        "value",
        "description",
        "version",
        "modified",
    ]
    .map(String::from);
    let row = |time: f64| {
        vec![
            json!({"text":"us-east-1"}),
            json!({"text":"/parity/blue/a"}),
            json!({"text":"String"}),
            json!({"text":"blue"}),
            json!({"text":""}),
            json!({"integer":1}),
            json!({"real":time.to_bits()}),
        ]
    };
    let good =
        |right: &[Value]| tracker.saved("aws_ssm_parameters", &columns, &row(times.0), right);
    assert!(good(&row(times.1))?);
    assert!(!good(&row(2222.334))?);
    let mut bad = row(times.1);
    bad[3] = json!({"text":"green"});
    assert!(!good(&bad)?);
    Ok(())
}
