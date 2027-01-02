//! The scripts of a build and the files that carry its state between shells.

pub const SOURCE: &str = "/codebuild/output/src/src";
pub const DIRECTORY: &str = "/codebuild/output/tmp";
/// The environment, the options and the working directory that a command
/// leaves for a shell that starts after it.
pub const STATE: &str = "/codebuild/output/tmp/env.sh";

/// Runs in every shell before its first command. env.sh is `STATE`, trap.sh
/// holds the EXIT trap of the build, and traps.sh the answer of the shell to
/// the question which traps it has.
const SHELL: &str = r#"command -v __build_state >/dev/null || {
exec 2>&1
__build_state() { export PWD; { export -p; set +o; } >|/codebuild/output/tmp/env.sh; }
__build_exit() { set -- "$?"; __build_state; if (exit "$1"); then . /codebuild/output/tmp/trap.sh; else . /codebuild/output/tmp/trap.sh; fi; }
__build_end() {
__build_state
{ printf 'set -- "$1" '; trap; } >|/codebuild/output/tmp/traps.sh; . /codebuild/output/tmp/traps.sh
[ "${5-} ${4-}" = "EXIT __build_exit" ] || { [ "${5-}" = EXIT ] || set -- "$1"; printf '%s\n' "${4-}" >|/codebuild/output/tmp/trap.sh; trap __build_exit EXIT; }
set +a
__build_status=$1
}
. /codebuild/output/tmp/env.sh
cd "$PWD" || exit
: >|/codebuild/output/tmp/trap.sh
trap __build_exit EXIT
}
set -a
CODEBUILD_BUILD_SUCCEEDING="#;

/// Runs one command in the shell that the commands share. A command can end
/// that shell, for example with exit, or by a failure after set -e. The next
/// command then gets a new one, which continues with the stored state. The
/// state is kept on every way out, so a failed command still leaves the
/// variables it set. A command may set an EXIT trap of its own, which then runs
/// at the end of the shell, after the state is kept. __build_status tells the
/// agent the status of the command, and is no variable of the build.
pub fn command(command: &str, succeeding: bool) -> String {
    format!(
        "{SHELL}{}\n{command}\n\n{{ __build_end \"$?\"; }} 2>/dev/null\n",
        u8::from(succeeding)
    )
}

/// Starts the shell that the commands of version 0.2 share, and stores its
/// environment.
pub fn start() -> String {
    format!("cd {SOURCE} && export PWD && export -p >|{STATE}\n")
}

/// Prints the text that a shell word expands to. The options that a command
/// set do not matter for it.
pub fn expand(word: &str) -> String {
    format!(". {STATE}\nset +eux\ncd \"$PWD\" || exit\nprintf %s \"{word}\"\n")
}
