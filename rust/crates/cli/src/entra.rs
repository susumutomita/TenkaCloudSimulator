//! The commands of the synthetic Entra directory, of its SAML sign-in and of the
//! OpenID Connect verification fixture. All of them serve this computer only.
pub(crate) mod files;
pub(crate) mod listener;
pub(crate) mod pace;
pub(crate) mod private;

mod client;
mod enrollment;
mod fixture;
mod graph;
mod operations;
mod register;
mod saml;

use openssl::ssl::{SslAcceptor, SslMethod};
use std::{io::Write, process::ExitCode, sync::Arc, time::Duration};
use tenka_simulator::NativeHost;
use tenkacloud_simulator::Options;
use tokio::sync::watch;

/// An error is one line for each problem, without private paths or secrets.
pub(crate) type Result<T = ()> = std::result::Result<T, String>;

pub(crate) const FIXTURE: &str = "entra-verification-fixture";

/// Reports both problems in the order in which they came up.
pub(crate) fn also(first: Result, second: Result) -> Result {
    match (first, second) {
        (Err(first), Err(second)) => Err(format!("{first}\n{second}")),
        (first, second) => first.and(second),
    }
}

/// The text of a system error, without its number.
pub(crate) fn errno(error: &std::io::Error) -> String {
    let text = error.to_string();
    let text = text.split(" (os error").next().unwrap_or_default();
    let mut letters = text.chars();
    letters.next().map_or_else(String::new, |first| {
        first.to_lowercase().chain(letters).collect()
    })
}

/// Prints one complete record. Its reader can act on it at once.
pub(crate) fn publish(record: &str) -> Result {
    let mut output = std::io::stdout().lock();
    output
        .write_all(record.as_bytes())
        .and_then(|()| output.flush())
        .map_err(|error| format!("write /dev/stdout: {}", errno(&error)))
}

/// One JSON document on one line. Markup characters are escaped, so that the
/// text can stand in a page.
pub(crate) fn json_text(value: &impl serde::Serialize) -> Result<String> {
    let mut text = serde_json::to_string(value).map_err(|error| error.to_string())?;
    for (plain, escaped) in [
        ("&", "\\u0026"),
        ("<", "\\u003c"),
        (">", "\\u003e"),
        ("\u{2028}", "\\u2028"),
        ("\u{2029}", "\\u2029"),
    ] {
        text = text.replace(plain, escaped);
    }
    Ok(text)
}

pub(crate) fn json_line(value: &impl serde::Serialize) -> Result<String> {
    json_text(value).map(|text| text + "\n")
}

/// A UUID in the usual groups.
pub(crate) fn is_id(text: &str) -> bool {
    text.len() == 36
        && text.bytes().enumerate().all(|(index, byte)| match index {
            8 | 13 | 18 | 23 => byte == b'-',
            _ => byte.is_ascii_hexdigit(),
        })
}

/// The end of a run, which everything in it can wait for.
#[derive(Clone)]
pub(crate) struct Stop(Arc<watch::Sender<bool>>);

impl Stop {
    pub(crate) fn new() -> Self {
        Self(Arc::new(watch::channel(false).0))
    }
    pub(crate) fn stop(&self) {
        self.0.send_replace(true);
    }
    pub(crate) fn stopped(&self) -> bool {
        *self.0.borrow()
    }
    pub(crate) async fn wait(&self) {
        // The sender lives as long as this value.
        let _ = self.0.subscribe().wait_for(|stopped| *stopped).await;
    }
    pub(crate) fn check(&self) -> Result {
        if self.stopped() {
            return Err("context canceled".into());
        }
        Ok(())
    }

    /// Ends with the first signal. Later ones do not disturb the cleanup.
    fn on_signals() -> std::io::Result<Self> {
        use tokio::signal::unix::{SignalKind, signal};
        let mut interrupt = signal(SignalKind::interrupt())?;
        let mut terminate = signal(SignalKind::terminate())?;
        let stop = Self::new();
        let on_signal = stop.clone();
        tokio::spawn(async move {
            tokio::select! { _ = interrupt.recv() => {} _ = terminate.recv() => {} }
            on_signal.stop();
        });
        Ok(stop)
    }
}

/// A new authority and the TLS 1.3 settings of one listener that it certifies.
pub(crate) struct Identity {
    pub(crate) authority: String,
    pub(crate) acceptor: SslAcceptor,
    /// The hash of the public key, for a browser that is told to trust it.
    pub(crate) pin: String,
}

impl Identity {
    pub(crate) fn new(lifetime: Duration) -> anyhow::Result<Self> {
        use base64::{Engine, engine::general_purpose::STANDARD};
        use sha2::{Digest, Sha256};
        let (authority, leaves) = crate::identity::issue(&NativeHost::default(), 1, lifetime)?;
        let public = leaves[0].certificate.public_key()?.public_key_to_der()?;
        Ok(Self {
            authority,
            acceptor: leaves[0]
                .acceptor(SslAcceptor::mozilla_modern_v5(SslMethod::tls_server())?)?,
            pin: STANDARD.encode(Sha256::digest(public)),
        })
    }
}

/// The time and the random values of this computer for the directory library.
fn host() -> tenka_sim_entra::Host {
    Arc::new(NativeHost::default())
}

pub(crate) fn owns(command: &str) -> bool {
    command == "entra-saml" || command == FIXTURE || command.starts_with("entra-graph ")
}

#[tokio::main]
pub(crate) async fn run(options: Options) -> ExitCode {
    // Every file of this process is for its owner alone.
    let _ = rustix::process::umask(rustix::fs::Mode::from_raw_mode(0o077));
    let result = match Stop::on_signals() {
        Ok(stop) => command(&options, &stop).await,
        Err(error) => Err(errno(&error)),
    };
    match result {
        Ok(()) => ExitCode::SUCCESS,
        Err(message) => {
            let _ = writeln!(std::io::stderr(), "{message}");
            ExitCode::FAILURE
        }
    }
}

async fn command(options: &Options, stop: &Stop) -> Result {
    match options.command() {
        "entra-saml" => saml::run(options, stop).await,
        "entra-graph serve" => graph::run(options, stop).await,
        "entra-graph register-application" => register::run(options, stop).await,
        FIXTURE => fixture::run(options, stop).await,
        operation => operations::run(operation, options, stop).await,
    }
}
