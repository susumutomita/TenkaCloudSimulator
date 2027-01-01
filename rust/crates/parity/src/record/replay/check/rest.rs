//! API Gateway IDs are established only by successful creation. API,
//! deployment and stage documents stay immutable in this fixture.
use super::super::gateway;
use super::*;

#[derive(Default)]
pub(in super::super) struct Rest {
    created: BTreeMap<String, (String, String)>,
}

fn key(kind: &str, object: &Value) -> Result<String> {
    let field = if kind == "stage" {
        "deploymentId"
    } else {
        "id"
    };
    let id = object[field].as_str().context("missing REST identifier")?;
    ensure!(gateway::id(id), "invalid REST identifier");
    Ok(format!("{kind}/{id}"))
}

// API Gateway emits Unix seconds from a whole millisecond clock,
// with no trailing fractional zeros.
fn stamp(raw: &str) -> Result<f64> {
    let (whole, fraction) = raw.split_once('.').unwrap_or((raw, ""));
    ensure!(
        !whole.starts_with('0')
            && !whole.is_empty()
            && !raw.ends_with('.')
            && fraction.len() <= 3
            && !fraction.ends_with('0')
            && whole
                .bytes()
                .chain(fraction.bytes())
                .all(|b| b.is_ascii_digit()),
        "invalid REST creation time"
    );
    Ok(raw.parse()?)
}

impl Rest {
    fn saved(&self, kind: &str, raw: &str, actual: &str) -> Result<bool> {
        let object: Value = serde_json::from_str(raw)?;
        let pair = self
            .created
            .get(&key(kind, &object)?)
            .context("unknown REST document")?;
        Ok(pair.0 == raw && pair.1 == actual)
    }
}

impl Check<'_> {
    fn rest_id(&mut self, path: &str, left: &Value, right: &Value, field: &str) -> Result<()> {
        let a = left[field].as_str().context("missing source REST ID")?;
        let b = right[field].as_str().context("missing candidate REST ID")?;
        self.id(
            path,
            a,
            b,
            gateway::id(a) && gateway::id(b) && !self.ids.forward.contains_key(a),
        );
        Ok(())
    }

    fn rest_created(&mut self, path: &str, kind: &str, left: &str, right: &str) -> Result<()> {
        let a: BTreeMap<String, &RawValue> = serde_json::from_str(left)?;
        let b: BTreeMap<String, &RawValue> = serde_json::from_str(right)?;
        let x = a
            .get("createdDate")
            .context("missing REST creation time")?
            .get();
        let y = b
            .get("createdDate")
            .context("missing REST creation time")?
            .get();
        let (old, new) = (stamp(x)?, stamp(y)?);
        let (date_a, date_b) = *self.clock.dates.last().context("missing REST Date")?;
        ensure!(
            (date_a - old).abs() <= 2. && (date_b - new).abs() <= 2.,
            "REST time outside creation response"
        );
        self.time(&format!("{path}/rest-created"), old, new);
        let mut expected = self.replace(left);
        for field in ["createdDate", "lastUpdatedDate"] {
            if field == "lastUpdatedDate" && kind != "stage" {
                continue;
            }
            ensure!(
                a.get(field).is_some_and(|v| v.get() == x)
                    && b.get(field).is_some_and(|v| v.get() == y),
                "initial REST times disagree"
            );
            expected = expected.replacen(
                &format!(r#""{field}":{x}"#),
                &format!(r#""{field}":{y}"#),
                1,
            );
        }
        if expected != right {
            self.diff(path)
        }
        let name = key(kind, &serde_json::from_str(left)?)?;
        ensure!(
            self.rest
                .created
                .insert(name, (left.into(), right.into()))
                .is_none(),
            "duplicate REST creation"
        );
        Ok(())
    }

    pub(super) fn rest_reply(
        &mut self,
        op: &str,
        status: u16,
        path: &str,
        left: &[u8],
        right: &[u8],
    ) -> Result<()> {
        if !matches!(status, 200 | 201) {
            if left != right {
                self.diff(path)
            }
            return Ok(());
        }
        let x = std::str::from_utf8(left)?
            .strip_suffix('\n')
            .context("REST reply framing")?;
        let y = std::str::from_utf8(right)?
            .strip_suffix('\n')
            .context("REST reply framing")?;
        let a: Value = serde_json::from_str(x)?;
        let b: Value = serde_json::from_str(y)?;
        if matches!(op, "CreateRestApi" | "CreateDeployment" | "CreateResource") {
            self.rest_id(path, &a, &b, "id")?;
            if op == "CreateRestApi" {
                self.rest_id(path, &a, &b, "rootResourceId")?
            }
        }
        let ok = match op {
            "CreateRestApi" => return self.rest_created(path, "api", x, y),
            "CreateDeployment" => return self.rest_created(path, "deployment", x, y),
            "CreateStage" => return self.rest_created(path, "stage", x, y),
            "GetRestApi" => self.rest.saved("api", x, y)?,
            "GetDeployment" => self.rest.saved("deployment", x, y)?,
            "GetStage" => self.rest.saved("stage", x, y)?,
            "GetRestApis" if a["item"].as_array().is_some_and(|items| !items.is_empty()) => {
                fn singleton(page: &str) -> Result<&str> {
                    page.strip_prefix(r#"{"item":["#)
                        .and_then(|p| p.strip_suffix("]}"))
                        .context("unexpected REST page")
                }
                self.rest.saved("api", singleton(x)?, singleton(y)?)?
            }
            _ => self.replace(x) == y,
        };
        if !ok {
            self.diff(path)
        } else if x != y {
            self.note("rest-binding", path)
        }
        Ok(())
    }

    pub(in super::super) fn rest_row(
        &mut self,
        table: &str,
        cols: &[String],
        path: &str,
        a: &[Value],
        b: &[Value],
    ) -> Result<()> {
        let kind = match table {
            "aws_apigateway_apis" => Some("api"),
            "aws_apigateway_deployments" => Some("deployment"),
            "aws_apigateway_stages" => Some("stage"),
            "aws_apigateway_resources" => None,
            _ => anyhow::bail!("unknown REST table"),
        };
        for ((col, x), y) in cols.iter().zip(a).zip(b) {
            let ok = if let (Some(raw), Some(actual)) = (x["text"].as_str(), y["text"].as_str()) {
                if col == "document"
                    && let Some(kind) = kind
                {
                    self.rest.saved(kind, raw, actual)?
                } else if matches!(
                    col.as_str(),
                    "id" | "api_id" | "parent_id" | "deployment_id"
                ) {
                    self.ids.forward.get(raw).is_some_and(|v| v == actual)
                } else {
                    self.replace(raw) == actual
                }
            } else {
                x == y
            };
            let field = format!("{path}/{col}");
            if !ok {
                self.diff(&field)
            } else if x != y {
                self.note("rest-binding", &field)
            }
        }
        Ok(())
    }
}

#[test]
fn creation_and_stage_clocks_are_canonical() {
    for s in ["1730000000", "1730000000.1", "1730000000.001"] {
        assert!(stamp(s).is_ok())
    }
    for s in [
        "1730000000.",
        "1730000000.0",
        "1730000000.0011",
        "1e9",
        "NaN",
    ] {
        assert!(stamp(s).is_err())
    }
}

#[test]
fn creation_binds_document_after_restart() -> Result<()> {
    let mut rest = Rest::default();
    let x = r#"{"id":"ab12345678","createdDate":1730000000.1}"#;
    let y = r#"{"id":"bc12345678","createdDate":1730000040.2}"#;
    assert!(rest.saved("api", x, y).is_err());
    rest.created
        .insert("api/ab12345678".into(), (x.into(), y.into()));
    assert!(rest.saved("api", x, y)?);
    assert!(!rest.saved("api", x, &y.replace(".2", ".3"))?);
    assert!(!rest.saved("api", x, x)?);
    assert!(rest.saved("deployment", x, y).is_err());
    Ok(())
}
