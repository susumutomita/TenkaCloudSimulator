//! The loader supplies only invocation data. Authority and provider
//! credentials never appear here. Preserve JSON token spelling for Python.
use crate::{
    exchange::MAX_OUTPUT,
    execution::Execution,
    names::{handler_path, package_metadata},
    tree::Tree,
};
use anyhow::{Context, Result, ensure};
use base64::prelude::*;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;
use std::{collections::BTreeMap, time::Duration};

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Input<'a> {
    program: BTreeMap<String, Option<String>>,
    handler: String,
    #[serde(borrow)]
    event: &'a RawValue,
    #[serde(default)]
    environment: BTreeMap<String, String>,
    #[serde(default)]
    context: BTreeMap<String, String>,
    #[serde(default)]
    modules: BTreeMap<String, String>,
    timeout_ms: Option<u64>,
    answer_ms: Option<u64>,
    #[serde(default)]
    capabilities: bool,
}

pub(crate) struct Task {
    pub tree: Tree,
    pub stdin: Vec<u8>,
    pub environment: Vec<String>,
    pub timeout: Duration,
    pub answer: Option<Duration>,
    pub capabilities: bool,
}

fn safe(path: &str) -> bool {
    !path.contains(['\\', '\0']) && path.split('/').all(|s| !matches!(s, "" | "." | ".."))
}

pub(crate) fn decode(input: &[u8]) -> Result<Task> {
    let input: Input<'_> = serde_json::from_slice(input)?;
    let timeout = input.timeout_ms.unwrap_or(30_000);
    ensure!((1..=60_000).contains(&timeout), "invalid deadline");
    ensure!(input.event.get().len() <= MAX_OUTPUT, "event too large");
    ensure!(
        input.environment.len() <= 64
            && input.context.len() <= 32
            && input
                .environment
                .iter()
                .chain(&input.context)
                .map(|(k, v)| k.len() + v.len())
                .sum::<usize>()
                <= 8192,
        "environment too large"
    );
    let mut environment = vec![];
    for (k, v) in input.environment {
        ensure!(
            !k.is_empty() && !k.contains(['=', '\0']) && !v.contains('\0'),
            "invalid environment"
        );
        environment.push(format!("{k}={v}"));
    }
    // The loader passes the already unpacked map. Recheck names, handler,
    // number of entries, and expanded size without accepting another ZIP.
    let module = handler_path(&input.handler).context("invalid handler")?;
    ensure!(
        input.program.len() <= 64 && matches!(input.program.get(&module), Some(Some(_))),
        "invalid program"
    );
    let mut tree = Tree::default();
    let mut remaining = 1usize << 20;
    for (name, entry) in input.program {
        ensure!(safe(&name), "invalid file path");
        let path = format!("var/task/{name}");
        if let Some(encoded) = entry {
            ensure!(
                name.ends_with(".py") || package_metadata(&name),
                "invalid program file"
            );
            let bytes = BASE64_STANDARD.decode(encoded)?;
            remaining = remaining
                .checked_sub(bytes.len())
                .context("program too large")?;
            tree.insert(&path, bytes);
        } else {
            for (i, _) in path.match_indices('/') {
                tree.directory(&path[..i]);
            }
            tree.directory(&path);
        }
    }
    ensure!(
        input.modules.is_empty() || input.capabilities,
        "unbound modules"
    );
    for (name, encoded) in input.modules {
        ensure!(safe(&name), "invalid module name");
        tree.insert(
            &format!("simulator/modules/{name}"),
            BASE64_STANDARD.decode(encoded)?,
        );
    }
    #[derive(Serialize)]
    struct Envelope<'a> {
        capabilities: bool,
        context: BTreeMap<String, String>,
        event: &'a RawValue,
        handler: String,
    }
    let mut stdin = serde_json::to_vec(&Envelope {
        capabilities: input.capabilities,
        context: input.context,
        event: input.event,
        handler: input.handler,
    })?;
    stdin.retain(|b| !matches!(b, b'\r' | b'\n'));
    stdin.push(b'\n');
    Ok(Task {
        tree,
        stdin,
        environment,
        timeout: Duration::from_millis(timeout),
        answer: input
            .answer_ms
            .filter(|n| *n != 0)
            .map(Duration::from_millis),
        capabilities: input.capabilities,
    })
}

pub(crate) fn encode(result: Execution) -> Result<Vec<u8>> {
    Ok(serde_json::to_vec(&serde_json::json!({
        "payload":BASE64_STANDARD.encode(result.payload),
        "function_error":result.function_error,
        "logs":BASE64_STANDARD.encode(result.logs),
        "log_end":BASE64_STANDARD.encode(result.log_end),
        "log_tail":BASE64_STANDARD.encode(result.log_tail),
        "stopped":result.stopped.map(|reason|format!("{reason:?}"))
    }))?)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::tree::{Files, Node};
    use serde_json::json;
    use std::sync::Arc;
    #[test]
    fn browser_input_is_a_private_mount_and_one_line() -> Result<()> {
        let package=br#"{"handler":"index.handler","program":{"index.py":"YWJj"},"context":{"name":"test"},"environment":{"A":"B"},"timeout_ms":2000,"answer_ms":100,"event":[
18446744073709551617
]}"#;
        let task = decode(package)?;
        let files = Files([Arc::default(), Arc::new(task.tree)]);
        assert!(
            matches!(files.find("var/task/index.py"),Some(Node::File(bytes)) if &*bytes==b"abc")
        );
        assert_eq!(task.environment, ["A=B"]);
        assert_eq!(task.timeout, Duration::from_secs(2));
        assert_eq!(task.answer, Some(Duration::from_millis(100)));
        assert!(!task.capabilities);
        assert!(std::str::from_utf8(&task.stdin)?.contains("[18446744073709551617]"));
        assert_eq!(task.stdin.iter().filter(|&&b| b == b'\n').count(), 1);
        let out = encode(Execution {
            payload: vec![0xff],
            ..Default::default()
        })?;
        assert_eq!(
            serde_json::from_slice::<serde_json::Value>(&out)?["payload"],
            "/w=="
        );
        Ok(())
    }
    #[test]
    fn browser_rejects_invalid_task_boundary() {
        let input = json!({"handler":"index.handler","program":{"index.py":""},"event":{}});
        for (key, value) in [
            ("program", json!({"index.py":"","../other.py":""})),
            ("handler", json!("../index.run")),
            ("timeout_ms", json!(60001)),
            ("environment", json!({"bad=key":"x"})),
            ("modules", json!({"helper.py":""})),
        ] {
            let mut v = input.clone();
            v[key] = value;
            assert!(decode(&serde_json::to_vec(&v).unwrap()).is_err());
        }
    }
}
