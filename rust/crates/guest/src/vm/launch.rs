//! Fixed paused launch contract for a trusted, fenced lifecycle owner.
//! There is no process launcher or socket operation in this module.
use super::prepare::Prepared;
use crate::qga::Context;
use anyhow::Result;
use std::path::{Path, PathBuf};

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Invocation {
    pub executable: PathBuf,
    pub args: Vec<String>,
    pub env: Vec<String>,
}

// encoding/json uses sorted map keys and HTML-safe JSON strings. Only the
// filename varies. Keep the order independent of serde_json feature flags.
fn filename(path: &Path) -> String {
    serde_json::Value::String(path.to_string_lossy().into_owned())
        .to_string()
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029")
}
impl Prepared {
    pub fn invocation(&self) -> Invocation {
        let root = format!(
            r#"{{"backing":null,"driver":"qcow2","file":{{"driver":"file","filename":{}}},"node-name":"root"}}"#,
            filename(&self.directory().join("root.qcow2"))
        );
        let seed = format!(
            r#"{{"driver":"raw","file":{{"driver":"file","filename":{}}},"node-name":"seed","read-only":true}}"#,
            filename(&self.directory().join("seed.iso"))
        );
        let memory = self.memory_mib.to_string();
        let mut args = vec![
            "-no-user-config",
            "-nodefaults",
            "-machine",
            "pc,accel=tcg",
            "-cpu",
            "max",
            "-m",
            &memory,
            "-smp",
            "1",
            "-S",
            "-uuid",
            &self.record().uuid,
            "-L",
            self.firmware.parent().unwrap().to_str().unwrap(),
            "-bios",
            self.firmware.to_str().unwrap(),
            "-display",
            "none",
            "-vga",
            "none",
            "-monitor",
            "none",
            "-serial",
            "none",
            "-nic",
            "none",
            "-no-reboot",
        ];
        #[cfg(target_os = "linux")]
        args.extend([
            "-sandbox",
            "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
        ]);
        let qmp = format!("unix:{},server=on,wait=off", self.qmp_socket().display());
        let qga = format!(
            "socket,id=qga,path={},server=on,wait=off",
            self.qga_socket().display()
        );
        args.extend([
            "-blockdev",
            &root,
            "-device",
            "virtio-blk-pci,drive=root",
            "-blockdev",
            &seed,
            "-device",
            "ide-cd,drive=seed",
            "-qmp",
            &qmp,
            "-device",
            "virtio-serial-pci",
            "-chardev",
            &qga,
            "-device",
            "virtserialport,chardev=qga,name=org.qemu.guest_agent.0",
        ]);
        let session;
        if let Some(path) = self.session_socket() {
            session = format!(
                "socket,id=session,path={},server=on,wait=off",
                path.display()
            );
            args.extend([
                "-chardev",
                &session,
                "-device",
                "virtserialport,chardev=session,name=org.tenkacloud.session.0",
            ]);
        }
        Invocation {
            executable: self.emulator.clone(),
            args: args.into_iter().map(String::from).collect(),
            env: Vec::new(),
        }
    }

    /// Called only after the owner durably binds the receipt and fences launch.
    /// Cancellation or uncertainty never permits replay or cleanup.
    pub fn launch<T>(
        &self,
        ctx: &Context,
        owner: impl FnOnce(&Context, Invocation) -> Result<T>,
    ) -> Result<T> {
        ctx.check()?;
        owner(ctx, self.invocation())
    }
}
