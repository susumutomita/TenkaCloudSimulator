use super::*;
use serde::{Deserialize, Serialize};

#[derive(Debug, Serialize, Deserialize)]
pub(super) struct Column {
    pub name: String,
    pub value: i32,
}

fn skip(s: &str) -> &str {
    s.trim_start_matches([' ', '\t', '\r', '\n'])
}
fn word(s: &str) -> (&str, &str) {
    let n = s
        .bytes()
        .enumerate()
        .take_while(|(i, b)| {
            b.is_ascii_alphabetic() || *b == b'_' || (*i > 0 && (b.is_ascii_digit() || *b == b'$'))
        })
        .count();
    s.split_at(n)
}
fn refuse(reason: &str) -> Failure {
    invalid(format!(
        "The simulator runs only SELECT statements whose select list holds integer literals in the int4 range, each with an optional AS alias, and no FROM clause or other clause ({reason})."
    ))
}

pub(super) fn parse(sql: &str) -> std::result::Result<(Vec<Column>, Option<String>), Failure> {
    if sql.len() > 200 * 1024 {
        return Err(invalid(
            "The SQL statement exceeds the maximum query statement size of 200 KB.",
        ));
    }
    let (start, mut s) = word(skip(sql));
    if !start.eq_ignore_ascii_case("select") || s == skip(s) {
        return Err(refuse("the statement must start with SELECT"));
    }
    let mut columns = vec![];
    let mut syntax = None;
    loop {
        s = skip(s);
        let digits = s.strip_prefix('-').unwrap_or(s);
        let n = digits.bytes().take_while(u8::is_ascii_digit).count();
        let integer = "each select-list item must be an integer literal";
        if n == 0 {
            return Err(refuse(integer));
        }
        let (literal, rest) = s.split_at(s.len() - digits.len() + n);
        let value = literal
            .parse::<i32>()
            .map_err(|_| refuse("integer literals must fit int4"))?;
        if rest
            .as_bytes()
            .first()
            .is_some_and(|b| b.is_ascii_alphabetic() || matches!(b, b'.' | b'_'))
        {
            return Err(refuse(integer));
        }
        s = skip(rest);
        let (keyword, tail) = word(s);
        let mut name = "?column?".to_string();
        if keyword.eq_ignore_ascii_case("as") && skip(tail) != tail {
            let (alias, remaining) = word(skip(tail));
            if alias.is_empty() {
                return Err(refuse(
                    "an alias must be an unquoted identifier of ASCII letters, digits, _ or $ that starts with a letter or _",
                ));
            }
            if alias.len() > 127 {
                return Err(refuse("an alias must be at most 127 bytes"));
            }
            name = alias.to_ascii_lowercase();
            if syntax.is_none() && rules::reserved(&name) {
                syntax = Some(format!("syntax error at or near \"{alias}\""));
            }
            s = skip(remaining);
        }
        columns.push(Column { name, value });
        if columns.len() > 1600 {
            return Err(refuse("at most 1600 select-list items"));
        }
        let Some(next) = s.strip_prefix(',') else {
            break;
        };
        s = next;
    }
    if !skip(s.strip_prefix(';').unwrap_or(s)).is_empty() {
        return Err(refuse(
            "only one statement without FROM, WHERE, comments, quoted aliases or other clauses is supported",
        ));
    }
    Ok((columns, syntax))
}

pub(super) fn execute(v: &Fields) -> std::result::Result<(), Failure> {
    rules::check_request(
        |k| v.contains_key(k),
        |k| field(v, k),
        v.get("WithEvent") == Some(&Raw::Bool(true)),
        get(v, "ResultFormat"),
    )
    .map_err(invalid)?;
    parse(field(v, "Sql")).map(|_| ())
}
