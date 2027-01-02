//! What a container image reports, in the words of Lambda, and what it prints.
use serde::Serialize;
use std::{
    fmt,
    process::ExitStatus,
    sync::{Mutex, PoisonError},
};

/// An error of a function.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize)]
pub struct Fault {
    #[serde(rename = "type")]
    pub kind: String,
    pub message: String,
    pub trace: Vec<String>,
    /// Lambda puts the ID of the request before the message.
    #[serde(skip)]
    pub request: bool,
}

impl Fault {
    pub fn new(kind: &str, message: impl Into<String>) -> Self {
        Self {
            kind: kind.into(),
            message: message.into(),
            ..Self::default()
        }
    }

    /// One whose message begins with the ID of the request.
    pub fn of_request(kind: &str, message: impl Into<String>) -> Self {
        Self {
            request: true,
            ..Self::new(kind, message)
        }
    }

    /// A reason that only this simulator has.
    pub fn ours(reason: impl fmt::Display) -> Self {
        let message = format!("TenkaCloud Simulator: {reason}");
        Self::new("TenkaCloudSimulator.ContainerError", message)
    }

    /// The fault as the event with this ID gets it.
    #[must_use]
    pub fn told(&self, id: &str) -> Self {
        let mut told = self.clone();
        if self.request {
            told.message = format!("RequestId: {id} Error: {}", self.message);
        }
        told
    }
}

/// How a process of the container engine ended. Nothing if that is unknown.
pub fn exit_status(status: Option<ExitStatus>) -> String {
    match status.map(|status| status.code()) {
        None => "the container engine lost the process".into(),
        // 128 + SIGKILL, which is also what a lack of memory causes.
        Some(Some(137)) => "signal: killed".into(),
        Some(code) => format!("exit status {}", code.unwrap_or(-1)),
    }
}

/// How the main process of an image ended.
pub fn exit_fault(status: Option<ExitStatus>) -> Fault {
    let message = match status {
        Some(status) if status.success() => "Runtime exited without providing a reason".into(),
        status => format!("Runtime exited with error: {}", exit_status(status)),
    };
    Fault::of_request("Runtime.ExitError", message)
}

const LIMIT: usize = 256 << 10;

/// Keeps the output of a container until an answer carries it.
#[derive(Default)]
pub struct Log(Mutex<(Vec<u8>, bool)>);

impl Log {
    pub fn write(&self, data: &[u8]) {
        let mut log = self.0.lock().unwrap_or_else(PoisonError::into_inner);
        let room = LIMIT - log.0.len();
        log.1 |= data.len() > room;
        log.0.extend_from_slice(&data[..data.len().min(room)]);
    }

    pub fn take(&self) -> String {
        let log = &mut *self.0.lock().unwrap_or_else(PoisonError::into_inner);
        let (data, lost) = std::mem::take(log);
        let (mut text, mut broken) = (String::new(), false);
        for part in data.utf8_chunks() {
            if !part.valid().is_empty() {
                text.push_str(part.valid());
                broken = false;
            }
            if !part.invalid().is_empty() && !broken {
                text.push('\u{FFFD}');
                broken = true;
            }
        }
        if lost {
            text += "\nTenkaCloud Simulator: the output was longer than 256 KiB, and the rest is lost\n";
        }
        text
    }
}

#[test]
fn a_log_has_a_limit_and_is_text() {
    let log = Log::default();
    log.write(b"a\xff\xfeb");
    assert_eq!(log.take(), "a\u{FFFD}b");
    log.write(&vec![b'x'; LIMIT - 1]);
    log.write(b"yz");
    let text = log.take();
    assert!(
        text[LIMIT - 2..].starts_with("xy\nTenkaCloud"),
        "{}",
        &text[LIMIT - 2..]
    );
    assert_eq!(log.take(), "");
}
