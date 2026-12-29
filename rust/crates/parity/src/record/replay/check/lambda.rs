//! Bind generated fields only on creation or revision. Reads and SQLite
//! snapshots, including after binary handoff, must reuse these exact values.
use super::{Check, HEX, date};
use anyhow::{Context, Result, ensure};
use serde_json::Value;
use std::collections::BTreeMap;

#[derive(Default)]
pub(in super::super) struct Tracker {
    pub(in super::super) team: String,
    saved: BTreeMap<(String, &'static str), Binding>,
}

#[derive(PartialEq, Debug)]
struct Binding {
    id: String,
    actual: String,
    time: String,
    observed: String,
}

impl Tracker {
    fn accept(&mut self, kind: &'static str, value: Binding, fresh: bool) -> bool {
        let key = (self.team.clone(), kind);
        if fresh {
            if self
                .saved
                .values()
                .any(|b| b.id == value.id || b.actual == value.actual)
            {
                return false;
            }
            self.saved.insert(key, value);
            true
        } else {
            self.saved.get(&key) == Some(&value)
        }
    }
}
fn field<'a>(value: &'a Value, key: &str) -> Result<&'a str> {
    value[key].as_str().context("missing Lambda property")
}

fn url_id(url: &str) -> Result<&str> {
    url.strip_prefix("https://")
        .and_then(|s| s.strip_suffix(".lambda-url.us-east-1.on.aws/"))
        .context("unexpected Lambda URL")
}

fn instant(kind: &str, s: &str) -> Result<f64> {
    if kind == "function" {
        ensure!(
            s.len() == 28 && s.as_bytes()[19] == b'.',
            "invalid LastModified"
        );
        date(&format!(
            "{}Z",
            s.strip_suffix("+0000").context("LastModified offset")?
        ))
    } else {
        ensure!(
            s.len() == 27 && s.as_bytes()[19] == b'.' && s.ends_with('Z'),
            "invalid CreationTime"
        );
        date(s)
    }
}

impl Check<'_> {
    fn bound(
        &mut self,
        path: &str,
        kind: &'static str,
        b: Binding,
        fresh: bool,
        x: &str,
        y: &str,
    ) -> Result<()> {
        let valid = HEX.is_match(&b.id) && HEX.is_match(&b.actual);
        if fresh {
            self.id(&format!("{path}/{kind}/id"), &b.id, &b.actual, valid);
            if kind != "policy" {
                self.time(
                    &format!("{path}/{kind}Time"),
                    instant(kind, &b.time)?,
                    instant(kind, &b.observed)?,
                );
            }
        }
        let mut mapped = x.replace(&b.id, &b.actual);
        if kind != "policy" {
            mapped = mapped.replace(&b.time, &b.observed);
        }
        if !valid || !self.lambda.accept(kind, b, fresh) || mapped != y {
            self.diff(path);
        } else if x != y {
            self.note("bound-lambda", path);
        }
        Ok(())
    }

    pub(in super::super) fn lambda_response(
        &mut self,
        path: &str,
        op: &str,
        x: &str,
        y: &str,
    ) -> Result<()> {
        let (kind, fresh) = match op {
            "lambda:CreateFunction" | "lambda:UpdateFunctionCode" => ("function", true),
            "lambda:GetFunction" | "lambda:GetFunctionConfiguration" | "lambda:ListFunctions" => {
                ("function", false)
            }
            "lambda:CreateFunctionUrlConfig" => ("url", true),
            "lambda:GetFunctionUrlConfig" => ("url", false),
            "lambda:GetPolicy" => (
                "policy",
                !self
                    .lambda
                    .saved
                    .contains_key(&(self.lambda.team.clone(), "policy")),
            ),
            _ => {
                if x != y {
                    self.diff(path)
                }
                return Ok(());
            }
        };
        let a: Value = serde_json::from_str(x)?;
        let b: Value = serde_json::from_str(y)?;
        if op == "lambda:ListFunctions" && a["Functions"].as_array().is_some_and(Vec::is_empty) {
            if x != y {
                self.diff(path)
            }
            return Ok(());
        }
        let parse = |v: &Value| -> Result<(String, String)> {
            let v = match op {
                "lambda:GetFunction" => &v["Configuration"],
                "lambda:ListFunctions" => &v["Functions"][0],
                _ => v,
            };
            Ok(match kind {
                "function" => (
                    field(v, "RevisionId")?.into(),
                    field(v, "LastModified")?.into(),
                ),
                "url" => {
                    let created = field(v, "CreationTime")?;
                    if !fresh {
                        ensure!(
                            field(v, "LastModifiedTime")? == created,
                            "URL clock changed"
                        )
                    }
                    (url_id(field(v, "FunctionUrl")?)?.into(), created.into())
                }
                _ => (field(v, "RevisionId")?.into(), String::new()),
            })
        };
        let (id, time) = parse(&a)?;
        let (actual, observed) = parse(&b)?;
        self.bound(
            path,
            kind,
            Binding {
                id,
                actual,
                time,
                observed,
            },
            fresh,
            x,
            y,
        )
    }

    pub(in super::super) fn lambda_row(
        &mut self,
        path: &str,
        table: &str,
        columns: &[String],
        a: &[Value],
        b: &[Value],
    ) -> Result<()> {
        let (kind, fields): (_, &[&str]) = match table {
            "aws_lambda_functions" => ("function", &["region", "name", "document", "code_bytes"]),
            "aws_lambda_resource_policies" => (
                "policy",
                &["region", "function_name", "revision", "document"],
            ),
            "aws_lambda_urls" => ("url", &["id", "region", "function_name", "created"]),
            _ => anyhow::bail!("unregistered Lambda table"),
        };
        ensure!(columns == fields, "Lambda schema changed");
        let parse = |r: &[Value]| -> Result<(String, String)> {
            Ok(match kind {
                "function" => {
                    let doc: Value = serde_json::from_str(field(&r[2], "text")?)?;
                    (
                        field(&doc, "Revision")?.into(),
                        field(&doc, "Modified")?.into(),
                    )
                }
                "url" => (field(&r[0], "text")?.into(), field(&r[3], "text")?.into()),
                _ => (field(&r[2], "text")?.into(), String::new()),
            })
        };
        let (id, time) = parse(a)?;
        let (actual, observed) = parse(b)?;
        self.bound(
            path,
            kind,
            Binding {
                id,
                actual,
                time,
                observed,
            },
            false,
            &serde_json::to_string(a)?,
            &serde_json::to_string(b)?,
        )
    }
}
#[cfg(test)]
mod tests {
    use super::*;
    fn binding(id: &str, t: &str) -> Binding {
        Binding {
            id: id.into(),
            actual: format!("second-{id}"),
            time: "record".into(),
            observed: t.into(),
        }
    }

    #[test]
    fn revision_and_clock_belong_to_their_team_and_version() {
        let mut tracker = Tracker::default();
        assert!(tracker.accept("function", binding("one", "first"), true));
        assert!(tracker.accept("function", binding("one", "first"), false));
        assert!(!tracker.accept("function", binding("one", "later"), false));
        assert!(tracker.accept("function", binding("two", "later"), true));
        assert!(!tracker.accept("function", binding("one", "first"), false));
        assert!(!tracker.accept("url", binding("two", "later"), true));
        tracker.team = "other".into();
        assert!(!tracker.accept("function", binding("two", "later"), false));
    }

    #[test]
    fn clock_precision_is_part_of_the_contract() {
        assert!(instant("function", "2026-01-02T03:04:05.123+0000").is_ok());
        assert!(instant("url", "2026-01-02T03:04:05.123456Z").is_ok());
        assert!(instant("url", "2026-01-02T03:04:05.123Z").is_err());
        assert!(instant("function", "2026-01-02T03:04:05.123+0100").is_err());
    }
}
