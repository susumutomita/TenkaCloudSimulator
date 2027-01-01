//! One operator-selected Apple helper, without a shell, a socket or the
//! environment of the simulator. The helper is native code with the
//! operator's authority, not a guest.
use super::{Backend, Error, Kind, Limit, Prompt, Stop, Text, bounded};
use serde::{Deserialize, Serialize};
use std::{
    path::{Path, PathBuf},
    process::Stdio,
    sync::atomic::AtomicBool,
    time::Duration,
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    process::Command,
};

const REQUEST_LIMIT: usize = 2 << 20;
const REPLY_LIMIT: u64 = 1 << 20;

pub struct Apple(PathBuf);

fn failure(kind: Kind, message: &str) -> Error {
    Error::Apple(kind, message.into())
}

impl Apple {
    /// Probes the helper once. It is never discovered or built implicitly.
    pub fn start(helper: &Path) -> Result<Self, Error> {
        if !cfg!(all(target_os = "macos", target_arch = "aarch64")) {
            return Err(failure(
                Kind::Unavailable,
                "The Apple Foundation Models backend requires an Apple silicon Mac.",
            ));
        }
        Self::check(helper)
    }

    fn check(helper: &Path) -> Result<Self, Error> {
        if !helper.is_absolute() {
            return Err(failure(
                Kind::Unavailable,
                "The Apple helper must be an explicit absolute executable path.",
            ));
        }
        #[expect(clippy::disallowed_methods, reason = "native helper of the operator")]
        let executable = std::fs::metadata(helper).is_ok_and(|info| {
            use std::os::unix::fs::PermissionsExt;
            info.is_file() && info.permissions().mode() & 0o111 != 0
        });
        if !executable {
            return Err(failure(
                Kind::Unavailable,
                "The configured Apple helper is missing or is not an executable file.",
            ));
        }
        let never = AtomicBool::new(false);
        let limit = Limit::new(Duration::from_secs(10), &never);
        if call(helper, "--check", Vec::new(), &limit)?.is_some() {
            return Err(failure(
                Kind::Failure,
                "The Apple availability check returned an unexpected generation result.",
            ));
        }
        Ok(Self(helper.to_owned()))
    }
}

/// The input of the helper, or why Apple cannot represent the request.
fn encode(prompt: &Prompt, model: &str) -> Result<Vec<u8>, Error> {
    #[derive(Serialize)]
    struct Message<'a> {
        role: &'a str,
        text: &'a str,
    }
    #[derive(Serialize)]
    #[serde(rename_all = "camelCase")]
    struct Request<'a> {
        version: u8,
        model: &'a str,
        system: &'a str,
        messages: Vec<Message<'a>>,
        max_tokens: u32,
        #[serde(skip_serializing_if = "Option::is_none")]
        temperature: Option<f64>,
        #[serde(skip_serializing_if = "Option::is_none")]
        top_p: Option<f64>,
        #[serde(skip_serializing_if = "Option::is_none")]
        top_k: Option<u32>,
    }
    let refuse = |message| Err(failure(Kind::Unrepresentable, message));
    if model != "system"
        || !(1..=8192).contains(&prompt.max_tokens)
        || prompt.turns.len().is_multiple_of(2)
    {
        return refuse(
            "The Apple request requires model system, alternating user/assistant turns and maxTokens 1–8192.",
        );
    }
    if prompt.top_p.is_some() && prompt.top_k.is_some() {
        return refuse("Apple supports topP or topK sampling, not both together.");
    }
    if prompt
        .temperature
        .is_some_and(|n| !(0.0..=1.0).contains(&n))
        || prompt.top_p.is_some_and(|n| !(n > 0.0 && n <= 1.0))
        || prompt.top_k.is_some_and(|n| !(1..=500).contains(&n))
    {
        return refuse(
            "Apple requires temperature 0–1, topP greater than 0 and at most 1, and topK 1–500.",
        );
    }
    if prompt
        .turns
        .iter()
        .enumerate()
        .any(|(i, turn)| turn.assistant != (i % 2 == 1))
    {
        return refuse("The Apple request has invalid conversation turns.");
    }
    let messages = prompt
        .turns
        .iter()
        .map(|turn| Message {
            role: super::role(turn),
            text: &turn.text,
        })
        .collect();
    let bytes = super::encode(&Request {
        version: 1,
        model,
        system: &prompt.system,
        messages,
        max_tokens: prompt.max_tokens,
        temperature: prompt.temperature,
        top_p: prompt.top_p,
        top_k: prompt.top_k,
    })
    .ok_or_else(|| {
        failure(
            Kind::Unrepresentable,
            "The Apple request options cannot be encoded.",
        )
    })?;
    if bytes.len() > REQUEST_LIMIT {
        return Err(failure(
            Kind::TooLarge,
            "The Apple request exceeds the native helper input bound.",
        ));
    }
    Ok(bytes)
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Reply {
    version: i64,
    error: Option<String>,
    result: Option<Generated>,
}

// The helper writes the field names of Go's result.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Generated {
    #[serde(rename = "Text", alias = "text", default)]
    text: String,
    #[serde(rename = "Stop", alias = "stop", default)]
    stop: String,
    #[serde(rename = "InputTokens", alias = "inputTokens", default)]
    input: i64,
    #[serde(rename = "OutputTokens", alias = "outputTokens", default)]
    output: i64,
}

/// Only fixed codes cross this boundary. Other text of the helper may quote
/// the prompt.
fn decode(output: &[u8]) -> Result<Option<Generated>, Error> {
    let reply = serde_json::from_slice::<Reply>(output)
        .ok()
        .filter(|reply| reply.version == 1)
        .ok_or_else(|| {
            failure(
                Kind::Failure,
                "The Apple helper returned an invalid protocol response.",
            )
        })?;
    let code = reply.error.unwrap_or_default();
    let (kind, reason) = match code.as_str() {
        "" => return Ok(reply.result),
        "deviceNotEligible" | "appleIntelligenceNotEnabled" | "modelNotReady" | "unsupportedOS" => {
            (Kind::Unavailable, code.as_str())
        }
        "busy" => (Kind::Busy, "model busy"),
        "timeout" => (Kind::Timeout, "model deadline exceeded"),
        "unsupported" | "tokenLimit" | "contextLimit" => (Kind::Unrepresentable, code.as_str()),
        _ => (Kind::Failure, "generation failed"),
    };
    Err(Error::Apple(
        kind,
        format!("Apple Foundation Models: {reason}; no fallback is selected."),
    ))
}

fn call(
    helper: &Path,
    mode: &str,
    input: Vec<u8>,
    limit: &Limit<'_>,
) -> Result<Option<Generated>, Error> {
    let broken = || {
        failure(
            Kind::Unavailable,
            "The configured Apple helper failed; no other backend is selected.",
        )
    };
    let output = bounded(limit, async {
        let mut child = Command::new(helper)
            .arg(mode)
            .env_clear()
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .kill_on_drop(true)
            .spawn()
            .map_err(|_| broken())?;
        let mut stdin = child.stdin.take().ok_or_else(broken)?;
        let stdout = child.stdout.take().ok_or_else(broken)?;
        // A helper may answer without reading all of its input.
        let write = async move {
            let _ = stdin.write_all(&input).await;
        };
        let read = async {
            let mut output = Vec::new();
            stdout
                .take(REPLY_LIMIT + 1)
                .read_to_end(&mut output)
                .await
                .map_err(|_| broken())?;
            if output.len() as u64 > REPLY_LIMIT {
                return Err(failure(
                    Kind::Failure,
                    "The Apple helper exceeded the output bound.",
                ));
            }
            Ok(output)
        };
        // A process that outlives the helper cannot hold its output open.
        let exit = async {
            let status = child.wait().await.map_err(|_| broken())?;
            status.success().then_some(()).ok_or_else(broken)
        };
        let io = async { tokio::join!(read, write).0 };
        tokio::pin!(io, exit);
        tokio::select! {
            output = &mut io => {
                let output = output?;
                exit.await?;
                Ok(output)
            }
            status = &mut exit => {
                status?;
                tokio::time::timeout(Duration::from_secs(1), io)
                    .await
                    .unwrap_or_else(|_| Err(broken()))
            }
        }
    })?;
    decode(&output)
}

impl Backend for Apple {
    fn name(&self) -> &'static str {
        "apple"
    }

    fn generate(&self, model: &str, prompt: &Prompt, limit: &Limit<'_>) -> Result<Text, Error> {
        let input = encode(prompt, model)?;
        let result = call(&self.0, "--generate", input, limit)?.filter(|r| {
            r.stop == "end" && r.input >= 0 && (0..i64::from(prompt.max_tokens)).contains(&r.output)
        });
        let Some(result) = result else {
            return Err(failure(
                Kind::Unrepresentable,
                "The Apple reply cannot truthfully represent a completed text turn below the requested token limit.",
            ));
        };
        Ok(Text {
            text: result.text,
            stop: Stop::End,
            input_tokens: result.input as u64,
            output_tokens: result.output as u64,
        })
    }
}

// These helpers are scripts at the process boundary. They are not the Swift
// helper and run no model.
#[cfg(test)]
#[expect(clippy::disallowed_methods, reason = "synthetic helper files")]
mod tests {
    use super::*;
    use crate::bedrock_runtime::Turn;
    use std::{os::unix::fs::PermissionsExt, sync::atomic::Ordering};

    fn helper(dir: &tempfile::TempDir, check: &str, generate: &str) -> PathBuf {
        let path = dir.path().join("helper");
        let _ = std::fs::remove_file(&path);
        let script =
            format!("#!/bin/sh\nif [ \"$1\" = --check ]; then\n{check}\nelse\n{generate}\nfi\n");
        std::fs::write(&path, script).unwrap();
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o700)).unwrap();
        path
    }

    fn prompt() -> Prompt {
        let turn = |assistant, text: &str| Turn {
            assistant,
            text: text.into(),
        };
        Prompt {
            system: "synthetic instructions".into(),
            turns: vec![
                turn(false, "synthetic first"),
                turn(true, "synthetic answer"),
                turn(false, "synthetic last"),
            ],
            max_tokens: 64,
            temperature: Some(0.4),
            top_p: Some(0.8),
            top_k: None,
        }
    }

    #[test]
    fn the_helper_gets_one_request_and_its_words_stay_behind_fixed_codes() {
        let dir = tempfile::tempdir().unwrap();
        let canceled = AtomicBool::new(false);
        let run = |generate: &str, timeout| {
            let apple = Apple(helper(&dir, "exit 9", generate));
            let limit = Limit::new(Duration::from_millis(timeout), &canceled);
            apple.generate("system", &prompt(), &limit)
        };
        let good = r#"printf '%s' '{"version":1,"result":{"Text":"synthetic reply","Stop":"end","InputTokens":9,"OutputTokens":3}}'"#;
        let input = r#"{"version":1,"model":"system","system":"synthetic instructions","messages":[{"role":"user","text":"synthetic first"},{"role":"assistant","text":"synthetic answer"},{"role":"user","text":"synthetic last"}],"maxTokens":64,"temperature":0.4,"topP":0.8}"#;
        let text = run(
            &format!("IFS= read -r input\n[ \"$input\" = '{input}' ] || exit 2\n[ -z \"$HOME\" ] || exit 3\n{good}"),
            9_000,
        )
        .ok()
        .unwrap();
        assert_eq!(
            (text.text.as_str(), text.input_tokens, text.output_tokens),
            ("synthetic reply", 9, 3)
        );
        let print = |value: &str| format!("printf '%s' '{value}'");
        for (generate, kind, message) in [
            (
                "echo secret >&2; exit 1".into(),
                Kind::Unavailable,
                "The configured Apple helper failed; no other backend is selected.",
            ),
            (
                print(r#"{"version":1,"error":"modelNotReady"}"#),
                Kind::Unavailable,
                "Apple Foundation Models: modelNotReady; no fallback is selected.",
            ),
            (
                print(r#"{"version":1,"error":"a synthetic secret"}"#),
                Kind::Failure,
                "Apple Foundation Models: generation failed; no fallback is selected.",
            ),
            (
                print(r#"{"version":1,"extra":true}"#),
                Kind::Failure,
                "The Apple helper returned an invalid protocol response.",
            ),
            (
                print(r#"{"version":1,"result":{"Text":"x","Stop":"end","OutputTokens":64}}"#),
                Kind::Unrepresentable,
                "The Apple reply cannot truthfully represent a completed text turn below the requested token limit.",
            ),
            (
                "exec /bin/cat /dev/zero".into(),
                Kind::Failure,
                "The Apple helper exceeded the output bound.",
            ),
        ] {
            assert_eq!(
                run(&generate, 9_000).err(),
                Some(failure(kind, message)),
                "{generate}"
            );
        }
        assert_eq!(
            run("exec /bin/sleep 30", 200).err(),
            Some(Error::Timeout(Duration::from_millis(200)))
        );
        canceled.store(true, Ordering::Release);
        assert_eq!(
            run("exec /bin/sleep 30", 9_000).err(),
            Some(Error::Canceled)
        );
    }

    #[test]
    fn startup_probes_the_helper_and_requests_are_checked_before_a_process() {
        let dir = tempfile::tempdir().unwrap();
        let start = |check: &str| Apple::check(&helper(&dir, check, "exit 1")).map(|_| ());
        assert_eq!(start(r#"printf '%s' '{"version":1}'"#), Ok(()));
        assert!(start("exit 1").is_err());
        assert!(start(r#"printf '%s' '{"version":1,"result":{"Text":"x"}}'"#).is_err());
        assert!(Apple::check(Path::new("helper")).is_err());
        assert!(Apple::check(dir.path()).is_err());
        let apple = Apple("/missing-helper-must-not-run".into());
        let never = AtomicBool::new(false);
        for change in [
            (|p| p.top_k = Some(4)) as fn(&mut Prompt),
            |p| p.top_p = Some(0.0),
            |p| p.turns[1].assistant = false,
            |p| {
                p.turns.pop();
            },
        ] {
            let mut prompt = prompt();
            change(&mut prompt);
            let limit = Limit::new(Duration::from_secs(1), &never);
            assert!(matches!(
                apple.generate("system", &prompt, &limit),
                Err(Error::Apple(Kind::Unrepresentable, _))
            ));
        }
        if !cfg!(all(target_os = "macos", target_arch = "aarch64")) {
            assert!(Apple::start(&dir.path().join("helper")).is_err());
        }
    }
}
