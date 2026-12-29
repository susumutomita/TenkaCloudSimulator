//! Standalone terminal admission without a participant STS binding.
use crate::handoff::{Fields, Scope};
use alloc::string::String;

pub const ISSUE: &str = "/_simulator/v1/terminal-handoffs";

pub struct Request<'a> {
    pub path: &'a str,
    pub method: &'a str,
    pub query: bool,
    pub escaped: bool,
    pub origin: bool,
    pub credentials: bool,
    pub terminal_cookie: bool,
    pub console_cookie: bool,
}

#[derive(Debug, PartialEq, Eq)]
pub enum Entry {
    Continue,
    Navigation,
    InvalidNavigation,
    PostRequired,
    Redeem,
    HandoffRequired,
    MixedAuthority,
    SessionUnavailable,
}

pub fn entry(request: Request<'_>) -> Entry {
    use Entry::*;
    match request.path {
        "/_simulator/terminal" => {
            return if request.method == "GET" && !request.query {
                Navigation
            } else {
                InvalidNavigation
            };
        }
        "/_simulator/terminal-redeem" => {
            return if request.method == "POST" && request.origin && !request.query {
                Redeem
            } else {
                PostRequired
            };
        }
        _ => {}
    }
    let channel = request.path.starts_with("/_simulator/v1/terminal-channel/");
    let terminal = channel
        || matches!(
            request.path,
            "/_simulator/v1/terminal-context" | "/_simulator/v1/terminal-control"
        );
    let console = request.method == "GET" && request.path.starts_with("/_simulator/console/");
    if !terminal && !console {
        return Continue;
    }
    if !request.terminal_cookie {
        // A console cookie must go through normal scope validation.
        return if terminal && !request.console_cookie {
            HandoffRequired
        } else {
            Continue
        };
    }
    if request.credentials || request.query || (request.escaped && !channel) {
        return MixedAuthority;
    }
    SessionUnavailable
}

pub fn valid_target(region: String, target: String) -> bool {
    Scope::validate(
        Fields {
            region,
            instance: Some(target),
            ..Fields::default()
        },
        false,
    )
    .is_ok()
}

pub fn valid_code(key: &[u8], length: usize, more: bool) -> bool {
    key == b"Code" && !more && length == 64
}
