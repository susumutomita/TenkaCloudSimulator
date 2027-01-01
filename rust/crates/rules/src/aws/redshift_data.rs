//! Redshift Data API request and statement metadata. Times are Unix milliseconds.
use alloc::{format, string::String};

const HOUR: i64 = 3_600_000;
pub const LIMIT: usize = 32 << 20;

pub fn statement_cutoff(now: i64) -> i64 {
    now - 24 * HOUR
}
pub fn token_cutoff(now: i64) -> i64 {
    now - 8 * HOUR
}

pub fn check_list(
    cluster: bool,
    workgroup: bool,
    role_level_false: bool,
) -> Result<(), &'static str> {
    if cluster && workgroup {
        return Err("ClusterIdentifier and WorkgroupName can't both be specified.");
    }
    if role_level_false {
        return Err(
            "RoleLevel false is not supported: the simulator identifies callers without IAM sessions, so every statement belongs to the caller's role.",
        );
    }
    Ok(())
}

pub fn list_options(status: Option<&str>, limit: Option<i64>) -> (&str, i64) {
    (
        status.filter(|s| !s.is_empty()).unwrap_or("FINISHED"),
        limit.filter(|n| *n > 0).unwrap_or(100),
    )
}

pub fn check_cluster(
    name: &str,
    status: &str,
    elapsed_ms: Option<i128>,
    node: &str,
) -> Result<(), String> {
    let status = if status == "creating" && elapsed_ms.is_some_and(|ms| ms >= 1000) {
        "available"
    } else {
        status
    };
    if status != "available" {
        return Err(format!(
            "Cluster {name} is not available (its status is {status})."
        ));
    }

    if !matches!(
        node,
        "rg.large"
            | "rg.xlarge"
            | "rg.4xlarge"
            | "rg.12xlarge"
            | "ra3.large"
            | "ra3.xlplus"
            | "ra3.4xlarge"
            | "ra3.16xlarge"
    ) {
        return Err(format!(
            "Cluster {name} has node type {node}: the Data API serves provisioned clusters of the rg.large, rg.xlarge, rg.4xlarge, rg.12xlarge, ra3.large, ra3.xlplus, ra3.4xlarge and ra3.16xlarge node types."
        ));
    }
    Ok(())
}

pub fn check_request<'a>(
    present: impl Fn(&str) -> bool,
    text: impl Fn(&str) -> &'a str,
    with_event: bool,
    format: Option<&str>,
) -> Result<(), String> {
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
        if present(k) {
            return Err(format!("{k} is not supported: {r}."));
        }
    }
    if with_event {
        return Err(String::from(
            "WithEvent true is not supported: the simulator sends no EventBridge events for statements.",
        ));
    }
    if let Some(fmt) = format
        && fmt != "JSON"
    {
        return Err(format!(
            "ResultFormat {fmt} is not supported: GetStatementResultV2 is not implemented, so only JSON results exist."
        ));
    }
    let required: &[&str] = if present("WorkgroupName") {
        for k in ["ClusterIdentifier", "DbUser"] {
            if present(k) {
                return Err(format!(
                    "{k} can't be specified with WorkgroupName: a statement on a workgroup connects as the calling IAM identity."
                ));
            }
        }
        &["Database"]
    } else {
        &["ClusterIdentifier", "Database", "DbUser"]
    };
    for k in required {
        if text(k).is_empty() {
            return Err(format!(
                "{k} is required: the simulator runs statements only with temporary credentials, on a provisioned cluster for a database user (ClusterIdentifier, Database and DbUser) or on a workgroup (WorkgroupName and Database)."
            ));
        }
    }
    for k in ["Database", "DbUser", "StatementName", "ClientToken", "Sql"] {
        if text(k)
            .bytes()
            .any(|b| b.is_ascii_control() && !(k == "Sql" && matches!(b, b'\n' | b'\r' | b'\t')))
        {
            return Err(format!("{k} must not contain control characters."));
        }
    }
    Ok(())
}

/// A completed statement retains one row only on success.
pub fn terminal(failed: bool) -> (&'static str, i64) {
    if failed {
        ("FAILED", -1)
    } else {
        ("FINISHED", 1)
    }
}

// Shared with Redshift Serverless namespace validation.
pub fn reserved(alias: &str) -> bool {
    const WORDS: &[&str] = &[
        "aes128",
        "aes256",
        "all",
        "allowoverwrite",
        "analyse",
        "analyze",
        "and",
        "any",
        "array",
        "as",
        "asc",
        "authorization",
        "az64",
        "backup",
        "between",
        "binary",
        "blanksasnull",
        "both",
        "bytedict",
        "bzip2",
        "case",
        "cast",
        "check",
        "collate",
        "column",
        "constraint",
        "create",
        "credentials",
        "cross",
        "current_date",
        "current_time",
        "current_timestamp",
        "current_user",
        "current_user_id",
        "default",
        "deferrable",
        "deflate",
        "defrag",
        "delta",
        "delta32k",
        "desc",
        "disable",
        "distinct",
        "do",
        "else",
        "emptyasnull",
        "enable",
        "encode",
        "encrypt",
        "encryption",
        "end",
        "except",
        "explicit",
        "false",
        "for",
        "foreign",
        "freeze",
        "from",
        "full",
        "globaldict256",
        "globaldict64k",
        "grant",
        "group",
        "gzip",
        "having",
        "identity",
        "ignore",
        "ilike",
        "in",
        "initially",
        "inner",
        "intersect",
        "interval",
        "into",
        "is",
        "isnull",
        "join",
        "leading",
        "left",
        "like",
        "limit",
        "localtime",
        "localtimestamp",
        "lun",
        "luns",
        "lzo",
        "lzop",
        "minus",
        "mostly16",
        "mostly32",
        "mostly8",
        "natural",
        "new",
        "not",
        "notnull",
        "null",
        "nulls",
        "off",
        "offline",
        "offset",
        "oid",
        "old",
        "on",
        "only",
        "open",
        "or",
        "order",
        "outer",
        "overlaps",
        "parallel",
        "partition",
        "percent",
        "permissions",
        "pivot",
        "placing",
        "primary",
        "raw",
        "readratio",
        "recover",
        "references",
        "rejectlog",
        "resort",
        "respect",
        "restore",
        "right",
        "select",
        "session_user",
        "similar",
        "snapshot",
        "some",
        "sysdate",
        "system",
        "table",
        "tag",
        "tdes",
        "text255",
        "text32k",
        "then",
        "timestamp",
        "to",
        "top",
        "trailing",
        "true",
        "truncatecolumns",
        "union",
        "unique",
        "unnest",
        "unpivot",
        "user",
        "using",
        "verbose",
        "wallet",
        "when",
        "where",
        "with",
        "without",
    ];
    WORDS.binary_search(&alias).is_ok()
}
