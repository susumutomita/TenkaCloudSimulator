//! Match the catalog reader's 16 KiB line bound, including its trailing LF.
//! Consume framing as we go so padded lengths never accumulate in memory.
use super::{Client, resp};
use std::io;

pub(super) trait Pipe {
    fn read(&mut self, bytes: &mut [u8]) -> impl Future<Output = io::Result<usize>> + Send;
    fn write(&mut self, bytes: &[u8]) -> impl Future<Output = io::Result<usize>> + Send;
}
impl Pipe for Client {
    async fn read(&mut self, bytes: &mut [u8]) -> io::Result<usize> {
        Client::read(self, bytes).await
    }
    async fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
        Client::write(self, bytes).await
    }
}
pub(super) struct Input {
    bytes: Vec<u8>,
    start: usize,
    end: usize,
}
fn invalid(_: resp::Error) -> io::Error {
    io::Error::new(io::ErrorKind::InvalidData, resp::Error::Protocol)
}
async fn read(pipe: &mut impl Pipe, dst: &mut [u8]) -> io::Result<usize> {
    match pipe.read(dst).await? {
        0 => Err(io::ErrorKind::UnexpectedEof.into()),
        n => Ok(n),
    }
}
impl Input {
    pub(super) fn new() -> Self {
        Self {
            bytes: vec![0; resp::MAX_LINE],
            start: 0,
            end: 0,
        }
    }
    pub(super) fn empty(&self) -> bool {
        self.start == self.end
    }
    async fn fill(&mut self, pipe: &mut impl Pipe) -> io::Result<()> {
        if self.start > 0 {
            self.bytes.copy_within(self.start..self.end, 0);
            self.end -= self.start;
            self.start = 0;
        }
        self.end += read(pipe, &mut self.bytes[self.end..]).await?;
        Ok(())
    }
    async fn length(&mut self, pipe: &mut impl Pipe, kind: u8, max: usize) -> io::Result<usize> {
        let mut scanned = 0;
        loop {
            let mut pending = &self.bytes[self.start..self.end];
            if pending.len() == resp::MAX_LINE || pending[scanned..].contains(&b'\n') {
                let n = resp::length(&mut pending, kind, max)
                    .map_err(invalid)?
                    .ok_or_else(|| invalid(resp::Error::Protocol))?;
                self.start = self.end - pending.len();
                return Ok(n);
            }
            scanned = pending.len();
            self.fill(pipe).await?;
        }
    }
    pub(super) async fn command(&mut self, pipe: &mut impl Pipe) -> io::Result<resp::Command> {
        let count = self.length(pipe, b'*', resp::MAX_ARGS).await?;
        let mut left = resp::MAX_COMMAND;
        let mut args = Vec::new();
        for _ in 0..count {
            let size = self.length(pipe, b'$', left).await?;
            let mut arg = vec![0; size + 2];
            let mut dst = arg.as_mut_slice();
            while !dst.is_empty() {
                if self.empty() {
                    if dst.len() >= self.bytes.len() {
                        let n = read(pipe, dst).await?;
                        dst = &mut dst[n..];
                        continue;
                    }
                    self.fill(pipe).await?;
                }
                let n = dst.len().min(self.end - self.start);
                dst[..n].copy_from_slice(&self.bytes[self.start..self.start + n]);
                self.start += n;
                dst = &mut dst[n..];
            }
            if !arg.ends_with(b"\r\n") {
                return Err(invalid(resp::Error::Protocol));
            }
            arg.truncate(size);
            args.push(arg);
            left -= size;
        }
        Ok(args)
    }
}

#[derive(Default)]
pub(super) struct Output(Vec<u8>);
async fn send(pipe: &mut impl Pipe, mut data: &[u8]) -> io::Result<()> {
    while !data.is_empty() {
        match pipe.write(data).await? {
            0 => return Err(io::ErrorKind::WriteZero.into()),
            n => data = &data[n..],
        }
    }
    Ok(())
}
impl Output {
    pub(super) async fn write(&mut self, pipe: &mut impl Pipe, mut bytes: &[u8]) -> io::Result<()> {
        const BUFFER: usize = 4096;
        while bytes.len() > BUFFER - self.0.len() {
            if self.0.is_empty() {
                return send(pipe, bytes).await;
            }
            let n = BUFFER - self.0.len();
            self.0.extend_from_slice(&bytes[..n]);
            self.flush(pipe).await?;
            bytes = &bytes[n..];
        }
        self.0.extend_from_slice(bytes);
        Ok(())
    }
    pub(super) async fn flush(&mut self, pipe: &mut impl Pipe) -> io::Result<()> {
        send(pipe, &self.0).await?;
        self.0.clear();
        Ok(())
    }
}
