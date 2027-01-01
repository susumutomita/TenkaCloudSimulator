#[cfg(unix)]
mod entra;
mod identity;
mod mqtt;
mod profile;
mod repair;
mod server;
use std::{io::Write, process::ExitCode};
use tenkacloud_simulator::{Invocation, parse};

#[expect(
    clippy::disallowed_macros,
    reason = "Only the standalone executable writes CLI diagnostics"
)]
fn main() -> ExitCode {
    #[cfg(target_os = "macos")]
    tenka_sim_guest::process::run_supervisor_if_requested();
    let Ok(args) = std::env::args_os()
        .skip(1)
        .map(|s| s.into_string())
        .collect::<Result<Vec<_>, _>>()
    else {
        eprintln!("invalid UTF-8 in simulator arguments");
        return ExitCode::FAILURE;
    };
    match parse(&args) {
        Ok(Invocation::Help(text)) => {
            // A reader such as `head` may have left before the end of the text.
            let mut output = std::io::stdout();
            let written = output.write_all(text.as_bytes());
            return match written.and_then(|()| output.flush()) {
                Ok(()) => ExitCode::SUCCESS,
                Err(_) => ExitCode::FAILURE,
            };
        }
        Err(error) => {
            print!("{}", error.stdout);
            eprintln!("{}", error.message);
        }
        Ok(Invocation::Run(options))
            if options
                .command()
                .starts_with("repair-ec2-native-main-route ") =>
        {
            match repair::run(&options) {
                Ok(text) => {
                    println!("{text}");
                    return ExitCode::SUCCESS;
                }
                Err(e) => eprintln!("{e}"),
            }
        }
        #[cfg(unix)]
        Ok(Invocation::Run(options)) if entra::owns(options.command()) => {
            return entra::run(options);
        }
        Ok(Invocation::Run(options)) => match server::run(options) {
            Ok(()) => return ExitCode::SUCCESS,
            Err(e) => eprintln!("{e:#}"),
        },
    }
    ExitCode::FAILURE
}
