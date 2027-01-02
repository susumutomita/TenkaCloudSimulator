//! Readiness checks and inactive data for a future trusted supervisor.
//! Admission does not establish provenance, provide isolation or authorize
//! execution. Nothing in this module starts a VM or registers a service.

#[cfg(any(target_os = "linux", target_os = "macos"))]
mod image;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub use image::open_independent_image;
#[cfg(test)]
mod tests;

#[derive(Debug)]
pub enum Error {
    Plan,
    Io(std::io::Error),
}

impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Plan => f.write_str("unqualified HVF launch plan"),
            Self::Io(e) => e.fmt(f),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Io(e) => Some(e),
            Self::Plan => None,
        }
    }
}

impl From<std::io::Error> for Error {
    fn from(e: std::io::Error) -> Self {
        Self::Io(e)
    }
}

type Result<T> = std::result::Result<T, Error>;

fn generation_id(value: &str) -> bool {
    crate::session::valid_uuid(value) && value != "00000000-0000-0000-0000-000000000000"
}

// Check the actual Unix spelling. Path equality would hide redundant slashes
// and dot components, and the proposal may be inspected on another platform.
fn clean(path: &str) -> bool {
    path == "/"
        || path
            .strip_prefix('/')
            .is_some_and(|p| p.split('/').all(|s| !matches!(s, "" | "." | "..")))
}

/// Paths from the trusted asset owner. These carry no proof of file identity.
#[derive(Clone, Copy)]
pub struct Files<'a> {
    pub executable: &'a str,
    pub firmware: &'a str,
    pub writable_image: &'a str,
}

pub struct Plan {
    executable: String,
    args: Vec<String>,
}

pub struct Invocation {
    pub executable: String,
    pub args: Vec<String>,
    pub env: Vec<String>,
}

impl Plan {
    /// Independent data, explicitly empty environment. FD 3 is only a future
    /// supervisor requirement, never opened or inherited by this module.
    pub fn invocation(&self) -> Invocation {
        Invocation {
            executable: self.executable.clone(),
            args: self.args.clone(),
            env: vec![],
        }
    }
}

pub fn admit(os: &str, arch: &str, files: Files<'_>, generation: &str) -> Result<Plan> {
    if os != "darwin" || arch != "arm64" || !generation_id(generation) {
        return Err(Error::Plan);
    }
    let paths = [files.executable, files.firmware, files.writable_image];
    for (i, &path) in paths.iter().enumerate() {
        if !clean(path) || path.contains([',', '\0', '\r', '\n']) || paths[..i].contains(&path) {
            return Err(Error::Plan);
        }
    }
    let drive = format!("if=none,id=root,format=qcow2,file={}", files.writable_image);
    let args = [
        "-nodefaults",
        "-no-user-config",
        "-machine",
        "virt,accel=hvf",
        "-cpu",
        "host",
        "-m",
        "512",
        "-smp",
        "1",
        "-S",
        "-display",
        "none",
        "-monitor",
        "none",
        "-serial",
        "none",
        "-nic",
        "none",
        "-no-reboot",
        "-uuid",
        generation,
        "-bios",
        files.firmware,
        "-drive",
        &drive,
        "-device",
        "virtio-blk-pci,drive=root",
        "-chardev",
        "socket,id=control,fd=3",
        "-mon",
        "chardev=control,mode=control",
    ]
    .into_iter()
    .map(str::to_owned)
    .collect();
    Ok(Plan {
        executable: files.executable.into(),
        args,
    })
}

pub struct SupervisorJob {
    label: String,
    executable: String,
}

pub fn propose_supervisor(executable: &str, generation: &str) -> Result<SupervisorJob> {
    if !generation_id(generation)
        || !clean(executable)
        || executable
            .chars()
            .any(|c| c.is_control() || matches!(c, '\u{fffe}' | '\u{ffff}'))
    {
        return Err(Error::Plan);
    }
    Ok(SupervisorJob {
        label: format!("local.tenkacloud.battle.{generation}"),
        executable: executable.into(),
    })
}

impl SupervisorJob {
    pub fn label(&self) -> &str {
        &self.label
    }

    /// Inactive proposal only. No environment dictionary is emitted because
    /// even an empty one would not clear inherited launchd variables.
    pub fn plist(&self) -> Vec<u8> {
        let executable = self
            .executable
            .replace('&', "&amp;")
            .replace('<', "&lt;")
            .replace('>', "&gt;")
            .replace('"', "&#34;")
            .replace('\'', "&#39;");
        format!(r#"<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>{}</string>
<key>ProgramArguments</key><array><string>{executable}</string></array>
<key>RunAtLoad</key><false/>
<key>KeepAlive</key><false/>
<key>AbandonProcessGroup</key><false/>
<key>ExitTimeOut</key><integer>2</integer>
</dict></plist>
"#,self.label).into_bytes()
    }
}
