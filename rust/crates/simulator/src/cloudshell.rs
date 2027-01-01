//! CloudShell routes after management authentication, origin checks and
//! redirects. Access validates the handoff with Scope::allows before dispatch.
use http::{Request, Response, header};
use percent_encoding::percent_decode_str;
#[cfg(all(
    feature = "aws-ssm",
    feature = "vm",
    any(target_os = "linux", target_os = "macos")
))]
mod configured;
#[cfg(test)]
mod tests;
#[cfg(all(
    feature = "aws-ssm",
    feature = "vm",
    any(target_os = "linux", target_os = "macos")
))]
pub use configured::{Opening, capabilities, handle};

const ROOT: &str = "/_simulator/v1/cloudshell";
const CHANNEL: &str = "/_simulator/v1/cloudshell/channel";
type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;

#[derive(PartialEq, Eq)]
enum Path {
    Control,
    Channel,
}
fn path(req: &Input) -> Option<Path> {
    // Match each mux segment separately. An encoded slash is not a delimiter.
    let raw = req.uri().path();
    let matches = |expected: &str| {
        raw.split('/')
            .map(|s| percent_decode_str(s).decode_utf8_lossy())
            .eq(expected.split('/'))
    };
    if matches(ROOT) {
        Some(Path::Control)
    } else if matches(CHANNEL) {
        Some(Path::Channel)
    } else {
        None
    }
}
fn error(status: u16, message: &str) -> Reply {
    Response::builder()
        .status(status)
        .header(header::CONTENT_TYPE, "text/plain; charset=utf-8")
        .header(header::X_CONTENT_TYPE_OPTIONS, "nosniff")
        .body(format!("{message}\n").into_bytes())
        .expect("fixed CloudShell error")
}

/// Whether the request is for one of the routes of CloudShell.
#[cfg(has_machines)]
pub(crate) fn asked(req: &Input) -> bool {
    path(req).is_some()
}

/// The routes are registered even when no battle bundle is configured.
pub fn unavailable(req: &Input) -> Option<Reply> {
    path(req)?;
    Some(error(
        501,
        "CloudShell needs a virtual machine. Start the simulator with a battle bundle.",
    ))
}

#[cfg(all(
    test,
    feature = "aws-ssm",
    feature = "vm",
    any(target_os = "linux", target_os = "macos")
))]
mod browser_tests;
