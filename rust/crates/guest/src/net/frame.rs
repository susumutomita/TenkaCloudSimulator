//! QEMU socket-netdev framing without FCS or offload headers.
//! An exclusive borrow serializes each direction. The owner enforces deadlines.
use std::{fmt, io};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
#[cfg(test)]
mod tests;

pub const MIN_FRAME_BYTES: usize = 14;
pub const MAX_FRAME_BYTES: usize = super::MAX_FRAME_BYTES;

#[derive(Debug)]
pub enum Error {
    Size,
    Failed,
    Io(io::Error),
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Size => f.write_str("guest Ethernet frame length out of bounds"),
            Self::Failed => f.write_str("guest Ethernet stream is unusable"),
            Self::Io(e) => e.fmt(f),
        }
    }
}
impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        if let Self::Io(e) = self {
            Some(e)
        } else {
            None
        }
    }
}

pub struct Decoder<R> {
    source: R,
    failed: bool,
}
impl<R: AsyncRead + Unpin> Decoder<R> {
    pub fn new(source: R) -> Self {
        Self {
            source,
            failed: false,
        }
    }
    pub async fn read_frame(&mut self) -> Result<Vec<u8>, Error> {
        // Cancellation at either await leaves the stream permanently failed.
        if std::mem::replace(&mut self.failed, true) {
            return Err(Error::Failed);
        }
        let len = self.source.read_u32().await.map_err(Error::Io)? as usize;
        if !(MIN_FRAME_BYTES..=MAX_FRAME_BYTES).contains(&len) {
            return Err(Error::Size);
        }
        let mut frame = vec![0; len];
        self.source
            .read_exact(&mut frame)
            .await
            .map_err(Error::Io)?;
        self.failed = false;
        Ok(frame)
    }
}
pub struct Encoder<W> {
    destination: W,
    failed: bool,
}
impl<W: AsyncWrite + Unpin> Encoder<W> {
    pub fn new(destination: W) -> Self {
        Self {
            destination,
            failed: false,
        }
    }
    pub async fn write_frame(&mut self, frame: &[u8]) -> Result<(), Error> {
        if self.failed {
            return Err(Error::Failed);
        }
        if !(MIN_FRAME_BYTES..=MAX_FRAME_BYTES).contains(&frame.len()) {
            return Err(Error::Size);
        }
        let mut packet = [0; 4 + MAX_FRAME_BYTES];
        let len = 4 + frame.len();
        packet[..4].copy_from_slice(&(frame.len() as u32).to_be_bytes());
        packet[4..len].copy_from_slice(frame);
        self.failed = true;
        if self
            .destination
            .write(&packet[..len])
            .await
            .map_err(Error::Io)?
            != len
        {
            return Err(Error::Io(io::Error::new(
                io::ErrorKind::WriteZero,
                "short write",
            )));
        }
        self.failed = false;
        Ok(())
    }
}
