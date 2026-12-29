//! Offline developer check of one already downloaded ARM asset. This command
//! never registers services, launches a VM or qualifies a Battle runtime.
use std::process::ExitCode;

#[cfg(not(any(target_os = "linux", target_os = "macos")))]
fn main() -> ExitCode {
    ExitCode::FAILURE
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
mod cli;
#[cfg(all(test, any(target_os = "linux", target_os = "macos")))]
mod tests;
#[cfg(any(target_os = "linux", target_os = "macos"))]
mod verify;

#[cfg(any(target_os = "linux", target_os = "macos"))]
fn main() -> ExitCode {
    use std::io;
    cli::run(
        std::env::args_os().skip(1),
        &mut io::stdout().lock(),
        &mut io::stderr().lock(),
    )
    .into()
}
