//! AWS CodeBuild: the names and the limits that its builds keep.
use alloc::string::String;
pub mod command;
pub mod source;

/// The documented page size of ListBuilds and ListBuildsForProject.
pub const PAGE: usize = 100;
/// The documented time that the history of a build is retained ("1 year"),
/// counted here as 365 days from the end of the build.
pub const RETENTION: i64 = 365 * 24 * 3600 * 1000;
/// The documented validity of a StartBuild idempotencyToken.
pub const TOKEN: i64 = 5 * 60 * 1000;
/// Simulator limits, not AWS quotas: the builds stored in one Region, and the
/// generations of projects of another store that keep a counter there.
pub const MAX_BUILDS: i64 = 1000;
pub const MAX_DELEGATED_GENERATIONS: i64 = 1000;
/// The longest timeout of a build, from the model.
pub const MAX_MINUTES: i64 = 2160;
/// The longest buildspec that the simulator interprets itself, in bytes.
pub const MAX_BUILDSPEC: usize = 16 << 10;
/// The most commands of one phase of such a buildspec.
pub const MAX_COMMANDS: usize = 100;
/// The name of the role session that a request was signed with. The host puts
/// it into the extensions of the request. A build that starts another one is
/// known by it.
#[derive(Clone, Debug)]
pub struct RoleSession(pub String);
/// The Region whose pipeline works without a request. The host puts it into the
/// extensions, and a request never has it.
#[derive(Clone, Debug)]
pub struct PipelineRegion(pub String);

/// Why a build without its worker failed.
pub const WORKER_FAILURE: &str = "Isolated CodeBuild worker unavailable or timed out";
pub const RUNTIME_MISSING: &str =
    "runtime-versions requires a build runtime the simulator does not provide";

fn word(byte: u8) -> bool {
    byte.is_ascii_alphanumeric() || byte == b'_'
}

/// The project that a build ID names. A build ID is the name of the project,
/// a colon and a UUID.
pub fn project_of(id: &str) -> Option<&str> {
    let (project, uuid) = id.split_once(':')?;
    let named = (2..=150).contains(&project.len())
        && project.as_bytes()[0].is_ascii_alphanumeric()
        && project.bytes().all(|b| word(b) || b == b'-');
    let hex = |part: &str| part.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'));
    let mut lengths = [8, 4, 4, 4, 12].into_iter();
    let shaped = uuid
        .split('-')
        .all(|part| lengths.next() == Some(part.len()) && hex(part));
    (named && shaped && lengths.next().is_none()).then_some(project)
}

/// Whether a text holds a C0 or C1 control character or DEL. A buildspec may
/// hold line breaks and tabs; no other text of a build may.
pub fn control(text: &str, buildspec: bool) -> bool {
    text.chars()
        .filter(|c| !(buildspec && matches!(c, '\n' | '\r' | '\t')))
        .any(|c| c < ' ' || ('\x7f'..='\u{9f}').contains(&c))
}

/// Why a build of these times cannot run, or none. `update` is whether the
/// project exists already, where -1 removes the limit.
pub fn project_limit(limit: f64, update: bool) -> Option<&'static str> {
    if limit >= 1. || update && limit == -1. {
        return None;
    }
    Some(if update {
        "concurrentBuildLimit must be at least 1, or -1 to remove the limit."
    } else {
        "concurrentBuildLimit must be at least 1."
    })
}

/// The name of an environment variable of a build.
pub fn variable_name(name: &str) -> bool {
    (1..=128).contains(&name.len())
        && !name.as_bytes()[0].is_ascii_digit()
        && name.bytes().all(word)
}

/// Whether the operator may select a variable for the history of builds, and a
/// worker may get it. There is no wildcard and no export of every input.
pub fn application_variable(name: &str) -> bool {
    const OWN: [&str; 8] = [
        "PATH",
        "HOME",
        "TMPDIR",
        "SHELL",
        "ENV",
        "BASH_ENV",
        "NODE_OPTIONS",
        "IFS",
    ];
    variable_name(name)
        && !["AWS_", "CODEBUILD_", "LD_"]
            .iter()
            .any(|own| name.starts_with(own))
        && !OWN.contains(&name)
}

/// Whether a worker may get this variable. Build metadata does not configure
/// its SDK: a Region must agree with that of the build, and an account number
/// is plain input that never selects an identity.
pub fn worker_variable(name: &str, value: &str, region: &str) -> bool {
    match name {
        "AWS_REGION" | "AWS_DEFAULT_REGION" => value == region,
        "AWS_ACCOUNT_ID" => value.len() == 12 && value.bytes().all(|b| b.is_ascii_digit()),
        _ => application_variable(name),
    }
}

/// A value that the history of a build may keep.
pub fn history_value(value: &str) -> bool {
    (1..=128).contains(&value.len()) && value.bytes().all(|b| word(b) || matches!(b, b'.' | b'-'))
}

/// The text as one word of a shell.
pub fn quoted(text: &str) -> String {
    alloc::format!("'{}'", text.replace('\'', r"'\''"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn names_keep_their_exact_shape() {
        let uuid = "0a1b2c3d-0000-4fff-8abc-0123456789ab";
        let id = |project: &str, uuid: &str| alloc::format!("{project}:{uuid}");
        assert_eq!(project_of(&id("tide-_1", uuid)), Some("tide-_1"));
        for bad in [
            id("t", uuid),
            id("-tide", uuid),
            id("tide", &uuid.to_uppercase()),
            id("tide", &uuid[1..]),
            id("tide", &alloc::format!("{uuid}-")),
            id(&"t".repeat(151), uuid),
            uuid.into(),
        ] {
            assert_eq!(project_of(&bad), None, "{bad}");
        }
        assert!(control("a\u{85}", true) && control("a\n", false) && !control("a\n", true));
        assert!(application_variable("STAGE") && !application_variable("AWS_X"));
        assert!(!application_variable("PATH") && !application_variable("1A"));
        assert!(worker_variable("AWS_REGION", "us-east-1", "us-east-1"));
        assert!(!worker_variable("AWS_REGION", "us-west-2", "us-east-1"));
    }
}
