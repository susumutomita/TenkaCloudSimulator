//! What the options give the builds of AWS CodeBuild.
use anyhow::Result;
use std::collections::BTreeSet;
use tenka_simulator::builds;
use tenkacloud_simulator::Options;

fn set(opts: &Options, name: &str) -> BTreeSet<String> {
    opts.values(name).iter().cloned().collect()
}

pub fn options(opts: &Options) -> Result<builds::Options> {
    Ok(builds::Options {
        history: set(opts, "codebuild-history-env"),
        #[cfg(unix)]
        worker: worker(opts)?,
    })
}

/// The workers on the sockets that the operator left open for this process.
#[cfg(unix)]
fn worker(opts: &Options) -> Result<Option<builds::Worker>> {
    let socket = |name: &str| match opts.get(name).unwrap_or("0").parse::<i32>()? {
        0 => Ok(None),
        number => inherited::stream(number).map(Some),
    };
    let Some(main) = socket("codebuild-worker-fd")? else {
        return Ok(None);
    };
    let child = socket("codebuild-child-worker-fd")?;
    let actions = set(opts, "codebuild-allow-action");
    Ok(Some(builds::Worker::new(main, child, actions)))
}

#[cfg(unix)]
mod inherited {
    use anyhow::{Result, anyhow, ensure};
    use rustix::net::{SocketType, sockopt::socket_type};
    use std::os::{fd::OwnedFd, unix::net::UnixStream};

    /// A descriptor of our own for the same file. Only its number names an
    /// inherited descriptor, so the kernel has to look it up.
    #[cfg(target_os = "linux")]
    fn duplicate(number: i32) -> rustix::io::Result<OwnedFd> {
        use rustix::process::{PidfdFlags, PidfdGetfdFlags, getpid, pidfd_getfd, pidfd_open};
        let process = pidfd_open(getpid(), PidfdFlags::empty())?;
        pidfd_getfd(process, number, PidfdGetfdFlags::empty())
    }
    #[cfg(not(target_os = "linux"))]
    fn duplicate(number: i32) -> rustix::io::Result<OwnedFd> {
        use rustix::fs::{Mode, OFlags, open};
        let flags = OFlags::RDWR | OFlags::CLOEXEC;
        open(format!("/dev/fd/{number}"), flags, Mode::empty())
    }

    pub fn stream(number: i32) -> Result<UnixStream> {
        let file = duplicate(number);
        let kind = file.as_ref().ok().and_then(|file| socket_type(file).ok());
        let (Ok(file), Some(kind)) = (file, kind) else {
            return Err(anyhow!(
                "CodeBuild worker requires a connected local socket pair"
            ));
        };
        let stream = UnixStream::from(file);
        // Both addresses can only be read of a connected Unix socket.
        ensure!(
            kind == SocketType::STREAM && stream.local_addr().is_ok() && stream.peer_addr().is_ok(),
            "CodeBuild worker requires a local stream socket"
        );
        stream.set_nonblocking(false)?;
        Ok(stream)
    }
}
