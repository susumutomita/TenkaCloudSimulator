// Adapted from susumutomita/TenkaCloud rust/crates/python at bacfbfc8b3ece00f6ef2f75e6d1525bbd7053cd8 (Apache-2.0).
// Changed to use TenkaCloudSimulator's stream protocol and read-only ZIP assets.
// Shared with the browser worker through bounded interpreter memory copies.
//! WASI Preview 1 over private streams and two immutable trees.
#![cfg_attr(
    not(target_family = "wasm"),
    expect(
        clippy::disallowed_methods,
        reason = "The native WASI host supplies bounded waits, clocks and entropy to the interpreter."
    )
)]

#[cfg(target_family = "wasm")]
pub(crate) use crate::browser::platform::{Guest, Instant};
use crate::tree::{Files, Node};
#[cfg(not(target_family = "wasm"))]
use std::borrow::Cow;
use std::sync::Arc;
use std::time::Duration;
#[cfg(not(target_family = "wasm"))]
pub(crate) use std::time::Instant;
#[cfg(not(target_family = "wasm"))]
use std::time::{SystemTime, UNIX_EPOCH};

const ROOT: u32 = 3;

const MAX_OPEN: usize = 128;

const BAD_FILE: i32 = 8;
const TOO_LARGE: i32 = 22;
const INVALID: i32 = 28;
const TOO_MANY: i32 = 33;
const NO_ENTRY: i32 = 44;
const NOT_SUPPORTED: i32 = 52;
const NOT_A_DIRECTORY: i32 = 54;
const READ_ONLY: i32 = 69;
const NO_SEEK: i32 = 70;

const DEVICE: u8 = 2;
const DIRECTORY: u8 = 3;
const FILE: u8 = 4;
// Preview 1 fdstat masks. No mounted file inherits a write right.
const READ: u64 = 1 << 1;
const WRITE: u64 = 1 << 6;
const STAT: u64 = 1 << 21;
const FILE_RIGHTS: u64 = STAT | READ | (1 << 2) | (1 << 5); // seek, tell
const DIRECTORY_RIGHTS: u64 = STAT | (1 << 13) | (1 << 14) | (1 << 18); // open, readdir, stat path

pub(crate) struct Stop(pub i32);
impl Stop {
    /// An address outside of the memory.
    pub const FAULT: Self = Self(21);
}

pub(crate) type Answer = Result<(), Stop>;

const fn refused<T>(code: i32) -> Result<T, Stop> {
    Err(Stop(code))
}

/// The memory of the interpreter.
#[cfg(not(target_family = "wasm"))]
pub(crate) struct Guest<'a>(pub &'a mut [u8]);

#[cfg(not(target_family = "wasm"))]
impl Guest<'_> {
    fn take(&self, at: u64, len: u64) -> Result<Cow<'_, [u8]>, Stop> {
        self.0
            .get(at as usize..at.saturating_add(len) as usize)
            .map(Cow::Borrowed)
            .ok_or(Stop::FAULT)
    }
    fn write(&mut self, at: u64, bytes: &[u8]) -> Answer {
        let end = at.saturating_add(bytes.len() as u64);
        self.0
            .get_mut(at as usize..end as usize)
            .ok_or(Stop::FAULT)?
            .copy_from_slice(bytes);
        Ok(())
    }
    fn random(&mut self, at: u64, length: u64) -> Answer {
        let bytes = self
            .0
            .get_mut(at as usize..(at + length) as usize)
            .ok_or(Stop::FAULT)?;
        getrandom::fill(bytes).map_err(|_| Stop(29))
    }
}
impl Guest<'_> {
    fn number(&mut self, at: u64, value: usize) -> Answer {
        self.write(at, &(value as u32).to_le_bytes())
    }
    fn long(&mut self, at: u64, value: u64) -> Answer {
        self.write(at, &value.to_le_bytes())
    }
    fn read<const N: usize>(&self, at: u64) -> Result<[u8; N], Stop> {
        let bytes = self.take(at, N as u64)?;
        bytes.as_ref().try_into().or(Err(Stop::FAULT))
    }
    fn text(&self, at: u64, length: u64) -> Result<String, Stop> {
        std::str::from_utf8(&self.take(at, length)?)
            .map(str::to_owned)
            .or(refused(INVALID))
    }
    /// The parts of memory that one read fills or one write empties.
    fn parts(&self, at: u64, count: u64) -> Result<Vec<(u64, u64)>, Stop> {
        if count > 1024 {
            return refused(INVALID);
        }
        let part = |index| {
            let number = |bytes| u64::from(u32::from_le_bytes(bytes));
            let start = number(self.read(at + index * 8)?);
            Ok((start, number(self.read(at + index * 8 + 4)?)))
        };
        (0..count).map(part).collect()
    }
}

#[derive(Clone)]
enum Open {
    Input,
    Log,
    Errors,
    Directory(String),
    File { content: Arc<[u8]>, at: usize },
}

pub(crate) struct Host {
    input: Vec<u8>,
    pub stdout: Vec<u8>,
    pub stderr: Vec<u8>,
    pub environment: Vec<String>,
    pub exchange: Option<crate::exchange::Channel>,
    #[cfg(target_family = "wasm")]
    pub sleep_ms: u32,
    pub answer: Option<Duration>,
    pub answer_timed_out: bool,
    pub closed: Option<Arc<std::sync::atomic::AtomicBool>>,
    pub cancelled: Option<Arc<std::sync::atomic::AtomicBool>>,
    pub deadline: Instant,
    start: Instant,
    pub overflow: bool,
    output_limit: usize,
    read: usize,
    files: Files,
    arguments: Vec<String>,

    open: Vec<Option<Open>>,
}
impl Host {
    pub fn new(
        files: Files,
        script: &str,
        input: Vec<u8>,
        deadline: Instant,
        output_limit: usize,
    ) -> Self {
        let root = Open::Directory(String::new());
        Self {
            files,
            input,
            overflow: false,
            start: Instant::now(),
            stdout: vec![],
            stderr: vec![],
            environment: vec![],
            exchange: None,
            #[cfg(target_family = "wasm")]
            sleep_ms: 0,
            answer: None,
            answer_timed_out: false,
            closed: None,
            cancelled: None,
            deadline,
            output_limit,
            read: 0,
            arguments: ["python", "-I", "-B", "-c", script]
                .map(str::to_owned)
                .into(),
            open: [Open::Input, Open::Log, Open::Errors, root]
                .map(Some)
                .into(),
        }
    }
    pub fn stopped(&self) -> bool {
        self.closed
            .iter()
            .chain(self.cancelled.iter())
            .any(|v| v.load(std::sync::atomic::Ordering::Acquire))
    }
    fn now(&self, clock: u32) -> Result<u64, Stop> {
        match clock {
            #[cfg(target_family = "wasm")]
            0 => Ok(crate::browser::platform::wall_nanos()),
            #[cfg(not(target_family = "wasm"))]
            0 => Ok(SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap_or_default()
                .as_nanos() as u64),
            1 => Ok(self.start.elapsed().as_nanos() as u64),
            _ => refused(INVALID),
        }
    }
    fn file(&mut self, file: u32) -> Result<&mut Open, Stop> {
        let open = self.open.get_mut(file as usize).and_then(Option::as_mut);
        open.ok_or(Stop(BAD_FILE))
    }

    /// The absolute path of what is named relative to an open directory.
    fn path(
        &mut self,
        guest: &mut Guest<'_>,
        from: u32,
        at: u64,
        length: u64,
    ) -> Result<String, Stop> {
        let named = guest.text(at, length)?;
        let Open::Directory(directory) = self.file(from)? else {
            return refused(NOT_A_DIRECTORY);
        };
        let mut parts: Vec<&str> = directory
            .split('/')
            .filter(|part| !part.is_empty())
            .collect();
        for part in named.split('/') {
            match part {
                "" | "." => {}
                ".." => {
                    parts.pop().ok_or(Stop(NO_ENTRY))?;
                }
                _ => parts.push(part),
            }
        }
        Ok(parts.join("/"))
    }

    fn strings(guest: &mut Guest<'_>, strings: &[String], table: u64, buffer: u64) -> Answer {
        let mut at = buffer;
        for (index, string) in (0..).zip(strings) {
            guest.number(table + index * 4, at as usize)?;
            guest.write(at, string.as_bytes())?;
            guest.write(at + string.len() as u64, &[0])?;
            at += string.len() as u64 + 1;
        }
        Ok(())
    }
    fn sizes(guest: &mut Guest<'_>, strings: &[String], count: u64, bytes: u64) -> Answer {
        let length: usize = strings.iter().map(|string| string.len() + 1).sum();
        guest.number(count, strings.len())?;
        guest.number(bytes, length)
    }

    fn args_get(&mut self, guest: &mut Guest<'_>, table: u64, buffer: u64) -> Answer {
        Self::strings(guest, &self.arguments, table, buffer)
    }
    fn args_sizes_get(&mut self, guest: &mut Guest<'_>, count: u64, bytes: u64) -> Answer {
        Self::sizes(guest, &self.arguments, count, bytes)
    }
    fn environ_get(&mut self, guest: &mut Guest<'_>, table: u64, buffer: u64) -> Answer {
        Self::strings(guest, &self.environment, table, buffer)
    }
    fn environ_sizes_get(&mut self, guest: &mut Guest<'_>, count: u64, bytes: u64) -> Answer {
        Self::sizes(guest, &self.environment, count, bytes)
    }

    fn clock_res_get(&mut self, guest: &mut Guest<'_>, _: u32, at: u64) -> Answer {
        guest.long(at, 1000)
    }
    fn clock_time_get(&mut self, guest: &mut Guest<'_>, clock: u32, _: u64, at: u64) -> Answer {
        guest.long(at, self.now(clock)?)
    }
    fn random_get(&mut self, guest: &mut Guest<'_>, at: u64, length: u64) -> Answer {
        guest.random(at, length)
    }
    fn sched_yield(&mut self, _: &mut Guest<'_>) -> Answer {
        Ok(())
    }

    fn fd_close(&mut self, _: &mut Guest<'_>, file: u32) -> Answer {
        self.file(file)?;
        self.open[file as usize] = None;
        Ok(())
    }
    fn fd_prestat_get(&mut self, guest: &mut Guest<'_>, file: u32, at: u64) -> Answer {
        if file != ROOT {
            return refused(BAD_FILE);
        }
        guest.number(at, 0)?;
        guest.number(at + 4, 1)
    }
    fn fd_prestat_dir_name(&mut self, guest: &mut Guest<'_>, file: u32, at: u64, _: u32) -> Answer {
        if file != ROOT {
            return refused(BAD_FILE);
        }
        guest.write(at, b"/")
    }
    fn fd_fdstat_get(&mut self, guest: &mut Guest<'_>, file: u32, at: u64) -> Answer {
        let (kind, rights, inherited) = match self.file(file)? {
            Open::Input => (DEVICE, STAT | READ, 0),
            Open::Log | Open::Errors => (DEVICE, STAT | WRITE, 0),
            Open::Directory(_) => (DIRECTORY, DIRECTORY_RIGHTS, FILE_RIGHTS | DIRECTORY_RIGHTS),
            Open::File { .. } => (FILE, FILE_RIGHTS, 0),
        };
        guest.write(at, &[0; 24])?;
        guest.write(at, &[kind])?;
        guest.long(at + 8, rights)?;
        guest.long(at + 16, inherited)
    }
    fn stat(guest: &mut Guest<'_>, at: u64, kind: u8, size: usize, name: &str) -> Answer {
        // The same file has the same number, whatever it was opened with.
        let number = name.bytes().fold(0xcbf2_9ce4_8422_2325, |hash: u64, byte| {
            (hash ^ u64::from(byte)).wrapping_mul(0x100_0000_01b3)
        });
        guest.write(at, &[0; 64])?;
        guest.long(at, 1)?;
        guest.long(at + 8, number)?;
        guest.write(at + 16, &[kind])?;
        guest.long(at + 24, 1)?;
        guest.long(at + 32, size as u64)
    }
    fn fd_filestat_get(&mut self, guest: &mut Guest<'_>, file: u32, at: u64) -> Answer {
        match self.file(file)? {
            Open::Input | Open::Log | Open::Errors => Self::stat(guest, at, DEVICE, 0, ""),
            Open::Directory(path) => Self::stat(guest, at, DIRECTORY, 0, path),
            Open::File { content, .. } => Self::stat(guest, at, FILE, content.len(), ""),
        }
    }
    fn path_filestat_get(
        &mut self,
        guest: &mut Guest<'_>,
        from: u32,
        _: u32,
        name: u64,
        length: u64,
        at: u64,
    ) -> Answer {
        let path = self.path(guest, from, name, length)?;
        match self.files.find(&path) {
            Some(Node::Directory) => Self::stat(guest, at, DIRECTORY, 0, &path),
            Some(Node::File(content)) => Self::stat(guest, at, FILE, content.len(), &path),
            None => refused(NO_ENTRY),
        }
    }
    fn path_open(&mut self, guest: &mut Guest<'_>, args: &[u64]) -> Answer {
        let &[from, _, name, length, options, rights, _, _, at] = args else {
            return refused(INVALID);
        };
        let path = self.path(guest, from as u32, name, length)?;
        let (create, directory, truncate) = (options & 1 != 0, options & 2 != 0, options & 8 != 0);
        let writes = rights & WRITE != 0;
        let open = match self.files.find(&path) {
            Some(Node::Directory) => Open::Directory(path),
            Some(Node::File(_)) if directory => return refused(NOT_A_DIRECTORY),
            Some(Node::File(_)) if writes || truncate => return refused(READ_ONLY),
            Some(Node::File(content)) => Open::File { content, at: 0 },
            None if create => return refused(READ_ONLY),
            None => return refused(NO_ENTRY),
        };
        let free = self.open.iter().position(Option::is_none);
        let file = free.unwrap_or(self.open.len());
        if file >= MAX_OPEN {
            return refused(TOO_MANY);
        }
        guest.number(at, file)?;
        if free.is_none() {
            self.open.push(None);
        }
        self.open[file] = Some(open);
        Ok(())
    }

    /// Fills the parts of memory from `source`.
    fn fill(guest: &mut Guest<'_>, parts: &[(u64, u64)], source: &[u8]) -> Result<usize, Stop> {
        let mut rest = source;
        for (at, length) in parts {
            let taken = rest.len().min(*length as usize);
            guest.write(*at, &rest[..taken])?;
            rest = &rest[taken..];
        }
        Ok(source.len() - rest.len())
    }
    fn fd_read(
        &mut self,
        guest: &mut Guest<'_>,
        file: u32,
        parts: u64,
        count: u64,
        length: u64,
    ) -> Answer {
        let into = guest.parts(parts, count)?;
        let read = match self.file(file)? {
            Open::Input => {
                if let Some(answer) = self.answer.take()
                    && let Some(limit) = Instant::now().checked_add(answer)
                    && limit < self.deadline
                {
                    self.deadline = limit;
                    self.answer_timed_out = true;
                    #[cfg(target_family = "wasm")]
                    crate::browser::platform::answer(answer);
                }
                if self.read == self.input.len()
                    && self.exchange.is_some()
                    && into.iter().any(|(_, len)| *len > 0)
                {
                    if let Some(reply) = self
                        .exchange
                        .as_mut()
                        .and_then(|channel| channel.reply.take())
                    {
                        self.input = reply;
                        self.read = 0;
                    } else {
                        #[cfg(target_family = "wasm")]
                        return refused(-3);
                        #[cfg(not(target_family = "wasm"))]
                        while !self.stopped() && Instant::now() < self.deadline {
                            std::thread::sleep(Duration::from_millis(1));
                        }
                        #[cfg(not(target_family = "wasm"))]
                        return refused(BAD_FILE);
                    }
                }
                let count = Self::fill(guest, &into, &self.input[self.read..])?;
                self.read += count;
                count
            }
            Open::File { content, at } => {
                let read = Self::fill(guest, &into, &content[(*at).min(content.len())..])?;
                *at += read;
                read
            }
            Open::Log | Open::Errors | Open::Directory(_) => return refused(BAD_FILE),
        };
        guest.number(length, read)
    }
    fn fd_pread(
        &mut self,
        guest: &mut Guest<'_>,
        file: u32,
        parts: u64,
        count: u64,
        from: u64,
        length: u64,
    ) -> Answer {
        let into = guest.parts(parts, count)?;
        let Open::File { content, .. } = self.file(file)? else {
            return refused(NO_SEEK);
        };
        let from = usize::try_from(from)
            .unwrap_or(usize::MAX)
            .min(content.len());
        let read = Self::fill(guest, &into, &content[from..])?;
        guest.number(length, read)
    }
    fn fd_seek(&mut self, guest: &mut Guest<'_>, file: u32, by: u64, from: u32, to: u64) -> Answer {
        let Open::File { content, at } = self.file(file)? else {
            return refused(NO_SEEK);
        };
        let base = match from {
            0 => 0,
            1 => *at as i64,
            2 => content.len() as i64,
            _ => return refused(INVALID),
        };
        let wanted = base.checked_add(by as i64);
        let wanted = wanted.and_then(|wanted| usize::try_from(wanted).ok());
        *at = wanted.ok_or(Stop(INVALID))?;
        guest.long(to, *at as u64)
    }
    fn fd_tell(&mut self, guest: &mut Guest<'_>, file: u32, to: u64) -> Answer {
        self.fd_seek(guest, file, 0, 1, to)
    }
    fn fd_write(
        &mut self,
        guest: &mut Guest<'_>,
        file: u32,
        parts: u64,
        count: u64,
        length: u64,
    ) -> Answer {
        let mut written = 0;
        for (at, part) in guest.parts(parts, count)? {
            match self.file(file)? {
                Open::Log | Open::Errors => {
                    if file == 1
                        && let Some(channel) = self.exchange.as_mut()
                    {
                        if !channel.write(&guest.take(at, part)?, &mut self.stdout, self.deadline) {
                            return refused(TOO_LARGE);
                        }
                        written += part as usize;
                        continue;
                    }
                    let dest = if file == 1 {
                        &mut self.stdout
                    } else {
                        &mut self.stderr
                    };
                    if dest.len() as u64 + part > self.output_limit as u64 {
                        self.overflow = true;
                        return refused(TOO_LARGE);
                    }
                    dest.extend_from_slice(&guest.take(at, part)?);
                }
                _ => return refused(BAD_FILE),
            }
            written += part as usize;
        }
        guest.number(length, written)
    }
    fn fd_readdir(
        &mut self,
        guest: &mut Guest<'_>,
        file: u32,
        at: u64,
        length: u64,
        from: u64,
        used: u64,
    ) -> Answer {
        let Open::Directory(path) = self.file(file)? else {
            return refused(NOT_A_DIRECTORY);
        };
        let path = path.clone();
        let mut entries = Vec::new();
        let names = (1_u64..).zip(self.files.list(&path));
        for (next, (name, directory)) in names.skip(usize::try_from(from).unwrap_or(usize::MAX)) {
            if entries.len() >= length as usize {
                break;
            }
            entries.extend(next.to_le_bytes());
            entries.extend(next.to_le_bytes());
            entries.extend((name.len() as u32).to_le_bytes());
            entries.extend([if directory { DIRECTORY } else { FILE }, 0, 0, 0]);
            entries.extend(name.as_bytes());
        }
        entries.truncate(length as usize);
        guest.write(at, &entries)?;
        guest.number(used, entries.len())
    }

    /// Only waits for time: whatever could be waited for in a file is always ready.
    fn poll_oneoff(
        &mut self,
        guest: &mut Guest<'_>,
        wanted: u64,
        happened: u64,
        count: u64,
        number: u64,
    ) -> Answer {
        if count == 0 || count > 64 {
            return refused(INVALID);
        }

        let mut soonest: Option<(u64, [u8; 8])> = None;
        let mut ready = 0_u64;
        for index in 0..count {
            let at = wanted + index * 48;
            let user: [u8; 8] = guest.read(at)?;
            let [kind] = guest.read(at + 8)?;
            if kind != 0 {
                guest.write(happened + ready * 32, &[0; 32])?;
                guest.write(happened + ready * 32, &user)?;
                guest.write(happened + ready * 32 + 10, &[kind])?;
                ready += 1;
                continue;
            }
            let until = u64::from_le_bytes(guest.read(at + 24)?);
            let absolute = u16::from_le_bytes(guest.read(at + 40)?) & 1 != 0;
            let wait = if absolute {
                until.saturating_sub(self.now(u32::from_le_bytes(guest.read(at + 16)?))?)
            } else {
                until
            };
            if soonest.is_none_or(|(sooner, _)| wait < sooner) {
                soonest = Some((wait, user));
            }
        }
        guest.number(number, ready.max(1) as usize)?;
        match soonest {
            Some((nanoseconds, user)) if ready == 0 => {
                guest.write(happened, &[0; 32])?;
                guest.write(happened, &user)?;
                let until = Instant::now()
                    .checked_add(Duration::from_nanos(nanoseconds))
                    .unwrap_or(self.deadline)
                    .min(self.deadline);
                #[cfg(target_family = "wasm")]
                {
                    self.sleep_ms = until
                        .saturating_duration_since(Instant::now())
                        .as_nanos()
                        .div_ceil(1_000_000) as u32;
                }
                #[cfg(not(target_family = "wasm"))]
                while !self.stopped() {
                    let left = until.saturating_duration_since(Instant::now());
                    if left.is_zero() {
                        break;
                    }
                    std::thread::sleep(left.min(Duration::from_millis(10)));
                }
                Ok(())
            }
            _ => Ok(()),
        }
    }
}

macro_rules! calls {
    ($($name:ident($($argument:ident: $kind:ty),*);)+) => {
        impl Host {
            /// A new CPython import requires a decision here before it can be linked.
            pub fn accepts(name: &str) -> bool {
                matches!(name, $(stringify!($name) | )+ "path_open" | "proc_exit" | "fd_advise" | "fd_sync" | "fd_datasync"
                    | "path_readlink" | "fd_fdstat_set_flags" | "fd_filestat_set_size"
                    | "fd_filestat_set_times" | "fd_pwrite" | "path_create_directory"
                    | "path_filestat_set_times" | "path_link" | "path_remove_directory"
                    | "path_rename" | "path_symlink" | "path_unlink_file"
                    | "sock_accept" | "sock_recv" | "sock_send" | "sock_shutdown")
            }
            pub fn call(&mut self, guest: &mut Guest<'_>, name: &str, given: &[u64]) -> Answer {
                if name == "path_open" { return self.path_open(guest, given); }
                let mut given = given.iter();
                match name {
                    $(stringify!($name) => {
                        $(let $argument = *given.next().ok_or(Stop(INVALID))? as $kind;)*
                        self.$name(guest, $($argument),*)
                    })+
                    "fd_advise" | "fd_sync" | "fd_datasync" => Ok(()),
                    // Nothing is a link.
                    "path_readlink" => refused(INVALID),
                    _ if name.starts_with("sock") => refused(NOT_SUPPORTED),
                    _ => refused(READ_ONLY),
                }
            }
        }
    };
}

calls! {
    args_get(table: u64, buffer: u64);
    args_sizes_get(count: u64, bytes: u64);
    environ_get(table: u64, buffer: u64);
    environ_sizes_get(count: u64, bytes: u64);
    clock_res_get(clock: u32, at: u64);
    clock_time_get(clock: u32, precision: u64, at: u64);
    random_get(at: u64, length: u64);
    sched_yield();
    fd_close(file: u32);
    fd_prestat_get(file: u32, at: u64);
    fd_prestat_dir_name(file: u32, at: u64, length: u32);
    fd_fdstat_get(file: u32, at: u64);
    fd_filestat_get(file: u32, at: u64);
    path_filestat_get(from: u32, flags: u32, name: u64, length: u64, at: u64);
    fd_read(file: u32, parts: u64, count: u64, length: u64);
    fd_pread(file: u32, parts: u64, count: u64, from: u64, length: u64);
    fd_seek(file: u32, by: u64, from: u32, to: u64);
    fd_tell(file: u32, to: u64);
    fd_write(file: u32, parts: u64, count: u64, length: u64);
    fd_readdir(file: u32, at: u64, length: u64, from: u64, used: u64);
    poll_oneoff(wanted: u64, happened: u64, count: u64, number: u64);
}
