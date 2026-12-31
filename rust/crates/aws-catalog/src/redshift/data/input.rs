use super::*;
use serde::{Deserialize, Serialize};

#[derive(Debug, Serialize, Deserialize)]
pub(super) struct Column {
    pub name: String,
    pub value: i32,
}

pub(in crate::redshift) fn reserved(alias: &str) -> bool {
    // Redshift reserved identifiers from the Go catalog.
    static WORDS: std::sync::LazyLock<std::collections::BTreeSet<&str>> =
        std::sync::LazyLock::new(|| {
            "aes128 aes256 all allowoverwrite analyse analyze and any array as asc authorization
        az64 backup between binary blanksasnull both bytedict bzip2 case cast check collate
        column constraint create credentials cross current_date current_time current_timestamp
        current_user current_user_id default deferrable deflate defrag delta delta32k desc
        disable distinct do else emptyasnull enable encode encrypt encryption end except
        explicit false for foreign freeze from full globaldict256 globaldict64k grant group
        gzip having identity ignore ilike in initially inner intersect interval into is isnull
        join leading left like limit localtime localtimestamp lun luns lzo lzop minus mostly16
        mostly32 mostly8 natural new not notnull null nulls off offline offset oid old on only
        open or order outer overlaps parallel partition percent permissions pivot placing
        primary raw readratio recover references rejectlog resort respect restore right select
        session_user similar snapshot some sysdate system table tag tdes text255 text32k then
        timestamp to top trailing true truncatecolumns union unique unnest unpivot user using
        verbose wallet when where with without"
                .split_ascii_whitespace()
                .collect()
        });
    WORDS.contains(alias)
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
            if syntax.is_none() && reserved(&name) {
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
    for (k, r) in [
        (
            "SecretArn",
            "the simulator does not read Secrets Manager secrets",
        ),
        ("Parameters", "named SQL parameters are not supported"),
        (
            "SessionKeepAliveSeconds",
            "Data API sessions are not simulated",
        ),
        ("SessionId", "Data API sessions are not simulated"),
    ] {
        if v.contains_key(k) {
            return Err(invalid(format!("{k} is not supported: {r}.")));
        }
    }
    if v.get("WithEvent") == Some(&Raw::Bool(true)) {
        return Err(invalid(
            "WithEvent true is not supported: the simulator sends no EventBridge events for statements.",
        ));
    }
    if let Some(fmt) = get(v, "ResultFormat")
        && fmt != "JSON"
    {
        return Err(invalid(format!(
            "ResultFormat {fmt} is not supported: GetStatementResultV2 is not implemented, so only JSON results exist."
        )));
    }
    let required: &[&str] = if v.contains_key("WorkgroupName") {
        for k in ["ClusterIdentifier", "DbUser"] {
            if v.contains_key(k) {
                return Err(invalid(format!(
                    "{k} can't be specified with WorkgroupName: a statement on a workgroup connects as the calling IAM identity."
                )));
            }
        }
        &["Database"]
    } else {
        &["ClusterIdentifier", "Database", "DbUser"]
    };
    for k in required {
        if field(v, k).is_empty() {
            return Err(invalid(format!(
                "{k} is required: the simulator runs statements only with temporary credentials, on a provisioned cluster for a database user (ClusterIdentifier, Database and DbUser) or on a workgroup (WorkgroupName and Database)."
            )));
        }
    }
    for k in ["Database", "DbUser", "StatementName", "ClientToken", "Sql"] {
        if field(v, k)
            .bytes()
            .any(|b| b.is_ascii_control() && !(k == "Sql" && matches!(b, b'\n' | b'\r' | b'\t')))
        {
            return Err(invalid(format!("{k} must not contain control characters.")));
        }
    }
    parse(field(v, "Sql")).map(|_| ())
}
