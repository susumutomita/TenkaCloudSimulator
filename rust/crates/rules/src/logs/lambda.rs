//! Lambda text log selection and automatic-delivery budgets.
use super::valid_group;
use alloc::{format, string::String, vec::Vec};
use core::time::Duration;

pub const GROUPS: i64 = 50;
pub const STREAMS: i64 = 200;
pub const EVENTS: i64 = 20_000;
pub const BYTES: i64 = 16 << 20;
const LINES: usize = 1000;
const OUTPUT: usize = 64 << 10;

pub fn config<'a>(
    fields: impl Iterator<Item = (&'a str, Option<&'a str>)>,
) -> Result<&'a str, &'static str> {
    let mut group = "";
    for field in fields {
        match field {
            ("LogFormat", Some("Text")) => {}
            ("LogGroup", Some(name)) if valid_group(name) && !name.starts_with("aws/") => {
                group = name
            }
            _ => return Err("LoggingConfig requires a valid LogGroup, and the LogFormat Text"),
        }
    }
    Ok(group)
}

pub fn destination(name: &str, group: &str, day: &str, environment: &str) -> (String, String) {
    let default = format!("/aws/lambda/{name}");
    if group.is_empty() || group == default {
        (default, format!("{day}/[$LATEST]{environment}"))
    } else {
        (
            group.into(),
            format!("{day}/{name}[$LATEST][{environment}]"),
        )
    }
}

pub fn execution_role(arn: &str) -> Option<&str> {
    arn.strip_prefix(crate::roles::PREFIX)
        .filter(|name| *name != crate::policy::ADMINISTRATOR)
}

pub enum Status<'a> {
    Success,
    CallerLeft,
    Deadline(&'a str),
    Stopped,
    FunctionError(&'a str, &'a str),
}

// Go strings.ToValidUTF8 emits one replacement per run of invalid bytes,
// including a partial UTF-8 character at the runtime's byte boundary.
fn valid_utf8(bytes: &[u8]) -> String {
    let mut text = String::new();
    let mut replacing = false;
    for chunk in bytes.utf8_chunks() {
        if !chunk.valid().is_empty() {
            text.push_str(chunk.valid());
            replacing = false;
        }
        if !chunk.invalid().is_empty() && !replacing {
            text.push('\u{fffd}');
            replacing = true;
        }
    }
    text
}

pub fn lines(id: &str, output: &[u8], elapsed: Duration, status: Status<'_>) -> Vec<String> {
    let mut lines = Vec::new();
    lines.push(format!("START RequestId: {id} Version: $LATEST"));
    let mut cut = output.len() >= OUTPUT;
    let text = valid_utf8(&output[..output.len().min(OUTPUT)]);
    for line in text.split('\n') {
        let line = line.split_once("\x1eTCSIM_").map_or(line, |(s, _)| s);
        if line.is_empty() {
            continue;
        }
        if lines.len() > LINES {
            cut = true;
            break;
        }
        lines.push(line.into());
    }
    if cut {
        lines.push(format!(
            "Simulator: the log has at most the first {LINES} lines and {OUTPUT} bytes of one run."
        ));
    }
    let seconds = elapsed.as_secs_f64();
    match status{
        Status::Success=>{},
        Status::CallerLeft=>lines.push(format!("Simulator: the caller stopped waiting after {seconds:.2} seconds, which stopped the function.")),
        Status::Deadline(utc)=>lines.push(format!("{utc} {id} Task timed out after {seconds:.2} seconds")),
        Status::Stopped=>lines.push(format!("RequestId: {id} Error: The simulator stopped the function: memory, output, cancellation or sandbox limit.")),
        Status::FunctionError(kind,message)=>lines.push(format!("[ERROR] {kind}: {message}")),
    }
    let duration = elapsed.as_micros() as f64 / 1000.0;
    let billed = elapsed.as_micros().div_ceil(1000);
    lines.push(format!("END RequestId: {id}"));
    lines.push(format!("REPORT RequestId: {id}\tDuration: {duration:.2} ms\tBilled Duration: {billed} ms\tMemory Size: 128 MB\t"));
    lines
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn frames_utf8_and_report() {
        let l = lines(
            "req",
            b"one\n\n\x1eTCSIM_RESULT {}\nkept\x1eTCSIM_CALL no\n\xff\xfd!\xff",
            Duration::from_nanos(1_234_999),
            Status::FunctionError("KeyError", "'buoy'"),
        );
        assert_eq!(
            l,
            [
                "START RequestId: req Version: $LATEST",
                "one",
                "kept",
                "�!�",
                "[ERROR] KeyError: 'buoy'",
                "END RequestId: req",
                "REPORT RequestId: req\tDuration: 1.23 ms\tBilled Duration: 2 ms\tMemory Size: 128 MB\t"
            ]
        );
    }
    #[test]
    fn limits_and_failures() {
        let output = "x\n".repeat(1001);
        let l = lines(
            "id",
            output.as_bytes(),
            Duration::from_secs(1),
            Status::Deadline("2026-01-02T00:00:00.123Z"),
        );
        assert_eq!(l.len(), 1005);
        assert_eq!(
            l[1001],
            "Simulator: the log has at most the first 1000 lines and 65536 bytes of one run."
        );
        assert_eq!(
            l[1002],
            "2026-01-02T00:00:00.123Z id Task timed out after 1.00 seconds"
        );
        let l = lines(
            "id",
            &alloc::vec![b'a';OUTPUT],
            Duration::ZERO,
            Status::CallerLeft,
        );
        assert!(l[2].starts_with("Simulator: the log"));
        assert!(l[3].contains("caller stopped waiting"));
    }
}
