//! The connection to one isolated worker. The worker belongs to the operator:
//! this process opens no listener for it and starts no program.
//!
//! A job is 20 bytes and an archive: 16 random bytes that name the job, and
//! the length with two flags. The worker answers with the name and a status of
//! two bytes. Status 257 is a call to an AWS service, and the answer to that
//! follows before the next status.
use std::{
    io::{Read, Write},
    os::unix::net::UnixStream,
    sync::Mutex,
    time::Duration,
};
use tenka_sim_catalog_compute::codebuild::ports::{Exit, Job};
use tenka_sim_core::Host;

#[cfg(test)]
mod tests;

const LIMIT: Duration = Duration::from_secs(15);
/// The flags of a job whose worker may call services, and of one that has
/// install commands.
const CALLS: u32 = 1 << 31;
const INSTALL: u32 = 1 << 30;
/// The status of a call, and the one before those of failed install commands.
const CALL: u16 = 257;
const INSTALLING: u16 = 512;
const MOST_CALLS: usize = 8;
/// The bytes of a call and of its answer, for JSON and for an S3 object.
const JSON: (usize, usize) = (16 << 10, 512 << 10);
const OBJECT: (usize, usize) = ((16 << 20) + 2048, (16 << 20) + 1);

/// A call to an AWS service as the SDK of the build made it.
pub struct Frame {
    pub region: String,
    pub service: String,
    pub target: String,
    pub payload: Vec<u8>,
}

/// The answer to a frame: an HTTP status and a body.
pub type Answer = (u16, Vec<u8>);

/// The operations of S3 that carry an object instead of JSON.
fn object(target: &str) -> bool {
    matches!(target, "S3.GetObject" | "S3.HeadObject" | "S3.PutObject")
}

impl Frame {
    fn read(data: &[u8], binary: bool) -> Option<Self> {
        let mut lines = data.splitn(4, |byte| *byte == b'\n');
        let mut text = |longest: usize| {
            let line = lines.next()?;
            (1..=longest)
                .contains(&line.len())
                .then(|| String::from_utf8_lossy(line).into_owned())
        };
        let (region, service, target) = (text(32)?, text(64)?, text(129)?);
        (binary == object(&target)).then_some(())?;
        Some(Self {
            region,
            service,
            target,
            payload: lines.next()?.to_vec(),
        })
    }
}

/// A connection with the time that its job has left.
struct Timed<'a> {
    stream: &'a UnixStream,
    host: &'a dyn Host,
    until: Duration,
}

impl Timed<'_> {
    fn left(&self) -> Option<Duration> {
        self.until
            .checked_sub(self.host.elapsed())
            .filter(|left| !left.is_zero())
    }
    fn send(&self, mut data: &[u8]) -> Option<()> {
        while !data.is_empty() {
            self.stream.set_write_timeout(Some(self.left()?)).ok()?;
            let sent = (&*self.stream).write(data).ok().filter(|sent| *sent > 0)?;
            data = &data[sent..];
        }
        Some(())
    }
    fn receive(&self, data: &mut [u8]) -> Option<()> {
        let mut at = 0;
        while at < data.len() {
            self.stream.set_read_timeout(Some(self.left()?)).ok()?;
            at += (&*self.stream)
                .read(&mut data[at..])
                .ok()
                .filter(|read| *read > 0)?;
        }
        Some(())
    }

    fn answer(&self, call: &dyn Fn(&Frame) -> Answer) -> Option<()> {
        let mut size = [0; 4];
        self.receive(&mut size)?;
        let size = u32::from_be_bytes(size);
        let binary = size & CALLS != 0;
        let (longest, most) = if binary { OBJECT } else { JSON };
        let size = usize::try_from(size & !CALLS).ok()?;
        (1..=longest).contains(&size).then_some(())?;
        let mut data = vec![0; size];
        self.receive(&mut data)?;
        let (status, body) = call(&Frame::read(&data, binary)?);
        ((200..=599).contains(&status) && (1..=most).contains(&body.len())).then_some(())?;
        self.send(&status.to_be_bytes())?;
        self.send(&u32::try_from(body.len()).ok()?.to_be_bytes())?;
        self.send(&body)
    }

    /// How the worker ended, or none when its words cannot be trusted.
    fn talk(
        &self,
        job: &Job,
        archive: &[u8],
        call: Option<&dyn Fn(&Frame) -> Answer>,
    ) -> Option<Exit> {
        let mut name = [0; 16];
        self.host.random(&mut name).ok()?;
        let mut size = u32::try_from(archive.len()).ok()?;
        if call.is_some() {
            size |= CALLS;
        }
        if job.has_install {
            size |= INSTALL;
        }
        self.send(&name)?;
        self.send(&size.to_be_bytes())?;
        self.send(archive)?;
        for count in 0.. {
            let mut reply = [0; 18];
            self.receive(&mut reply)?;
            (reply[..16] == name).then_some(())?;
            let status = u16::from_be_bytes([reply[16], reply[17]]);
            if status == CALL {
                self.answer(call.filter(|_| count < MOST_CALLS)?)?;
                continue;
            }
            let install = status.checked_sub(INSTALLING).map(u8::try_from);
            return Some(match (u8::try_from(status), install) {
                (Ok(status), _) => Exit::Build(status),
                (_, Some(Ok(status))) if status > 0 && job.has_install => Exit::Install(status),
                _ => Exit::Lost,
            });
        }
        None
    }
}

pub struct Channel(Mutex<Option<UnixStream>>);

impl Channel {
    pub fn new(stream: UnixStream) -> Self {
        Self(Mutex::new(Some(stream)))
    }

    /// Run one job. A busy worker takes no second one, and a worker that
    /// answers late or wrong gets no further job.
    pub fn run(&self, host: &dyn Host, job: &Job, call: Option<&dyn Fn(&Frame) -> Answer>) -> Exit {
        let (Some(archive), Ok(mut slot)) = (&job.archive, self.0.try_lock()) else {
            return Exit::Lost;
        };
        let Some(stream) = &*slot else {
            return Exit::Lost;
        };
        let timed = Timed {
            stream,
            host,
            until: host.elapsed() + LIMIT,
        };
        let exit = timed.talk(job, archive, call);
        if exit.is_none() {
            // Another descriptor of this process can hold the socket open.
            let _ = stream.shutdown(std::net::Shutdown::Both);
            *slot = None;
        }
        exit.unwrap_or(Exit::Lost)
    }
}
