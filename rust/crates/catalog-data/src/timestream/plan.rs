//! The statements that the simulator answers: a SELECT of named columns from
//! one table, with an optional measure, order by time and limit.
use regex::Regex;
use std::sync::LazyLock;
use tenka_sim_aws_catalog::{raw::Fault, value::Failure};

pub(super) const ROWS: usize = 128;
const STATEMENT: usize = 4096;
const COLUMNS: usize = 16;

static SELECT: LazyLock<Regex> = LazyLock::new(|| {
    let s = r"[\t\n\x0c\r ]";
    let name = r#"(?:"([A-Za-z0-9_.-]+)"|([A-Za-z_][A-Za-z0-9_]*))"#;
    Regex::new(&format!(
        r#"(?is)^{s}*SELECT{s}+([A-Za-z0-9_":, \t\r\n.-]+?){s}+FROM{s}+{name}{s}*\.{s}*{name}(?:{s}+WHERE{s}+measure_name{s}*={s}*'((?:[^']|'')*)')?(?:{s}+ORDER{s}+BY{s}+time(?:{s}+(ASC|DESC))?)?(?:{s}+LIMIT{s}+([0-9]+))?{s}*;?{s}*$"#
    ))
    .expect("constant pattern")
});
static DIMENSION: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"^(?:[A-Za-z_][A-Za-z0-9_]*|"[A-Za-z0-9_.-]+")$"#).expect("constant pattern")
});

#[derive(Debug, PartialEq)]
pub(super) enum Source {
    Time,
    Measure,
    Value,
    Dimension,
}

#[derive(Debug, PartialEq)]
pub(super) struct Column {
    pub name: String,
    pub kind: String,
    pub source: Source,
}

#[derive(Debug, PartialEq)]
pub(super) struct Plan {
    pub database: String,
    pub table: String,
    /// The measure that the statement asks for.
    pub measure: Option<String>,
    pub descending: bool,
    pub limit: usize,
    pub columns: Vec<Column>,
}

fn invalid(message: &str) -> Failure {
    Fault::invalid(message).into()
}

fn column(part: &str) -> Result<Column, Failure> {
    let name = part.trim();
    let lower = name.to_lowercase();
    let typed = |name: &str, kind: &str, source| Column {
        name: name.into(),
        kind: kind.into(),
        source,
    };
    Ok(match lower.as_str() {
        "time" => typed("time", "TIMESTAMP", Source::Time),
        "measure_name" => typed("measure_name", "VARCHAR", Source::Measure),
        _ => match lower.strip_prefix("measure_value::") {
            Some("double") => typed(&lower, "DOUBLE", Source::Value),
            Some("bigint") => typed(&lower, "BIGINT", Source::Value),
            Some("boolean") => typed(&lower, "BOOLEAN", Source::Value),
            Some("varchar") => typed(&lower, "VARCHAR", Source::Value),
            Some(_) => return Err(invalid("Unsupported measure column type.")),
            None if DIMENSION.is_match(name) => {
                typed(name.trim_matches('"'), "VARCHAR", Source::Dimension)
            }
            None => return Err(invalid("Unsupported SELECT column.")),
        },
    })
}

impl Plan {
    pub fn parse(text: &str) -> Result<Self, Failure> {
        if text.len() > STATEMENT {
            return Err(invalid("Local QueryString length exceeds 4096 bytes."));
        }
        let Some(found) = SELECT.captures(text) else {
            return Err(invalid(
                "Use a supported SELECT from one named Timestream database and table.",
            ));
        };
        let part = |i: usize| found.get(i).map_or("", |m| m.as_str());
        let limit = match part(8) {
            "" => ROWS,
            digits => digits
                .parse::<u32>()
                .ok()
                .filter(|&n| n <= i32::MAX as u32)
                .ok_or_else(|| invalid("Invalid LIMIT."))? as usize,
        };
        let columns = part(1)
            .split(',')
            .map(column)
            .collect::<Result<Vec<_>, _>>()?;
        if columns.len() > COLUMNS {
            return Err(invalid("Use 1 to 16 result columns."));
        }
        Ok(Self {
            database: format!("{}{}", part(2), part(3)),
            table: format!("{}{}", part(4), part(5)),
            measure: found.get(6).map(|m| m.as_str().replace("''", "'")),
            descending: part(7).eq_ignore_ascii_case("DESC"),
            limit: limit.min(ROWS),
            columns,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn statements_keep_quotes_order_and_limits() {
        let plan = Plan::parse(
            "select TIME, measure_value::Double, \"host.a\" from \"my-db\" . t \
             where measure_name = 'it''s' order by time desc limit 500 ;",
        )
        .unwrap();
        assert_eq!(
            (plan.database.as_str(), plan.table.as_str()),
            ("my-db", "t")
        );
        assert_eq!(plan.measure.as_deref(), Some("it's"));
        assert!(plan.descending && plan.limit == ROWS);
        let names: Vec<_> = plan.columns.iter().map(|c| c.name.as_str()).collect();
        assert_eq!(names, ["time", "measure_value::double", "host.a"]);
        let empty = Plan::parse("SELECT a FROM b.c WHERE measure_name=''").unwrap();
        assert_eq!(empty.measure.as_deref(), Some(""));
        for text in [
            "SELECT * FROM a.b",
            "SELECT a FROM b",
            "SELECT a,,b FROM c.d",
            "SELECT a FROM b.c LIMIT 2147483648",
            "SELECT measure_value::int FROM b.c",
            "SELECT a FROM b.c; DROP TABLE x",
            "SELECT a\u{a0}FROM b.c",
        ] {
            assert!(Plan::parse(text).is_err(), "{text}");
        }
    }
}
