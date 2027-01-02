use std::{fmt, io};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};

pub const CONTINUATION: u8 = 0;
pub const TEXT: u8 = 1;
pub const BINARY: u8 = 2;
pub const CLOSE: u8 = 8;
pub const PING: u8 = 9;
pub const PONG: u8 = 10;

#[derive(Debug, PartialEq, Eq)]
pub struct Frame {
    pub fin: bool,
    pub op: u8,
    pub data: Vec<u8>,
}

#[derive(Debug)]
pub enum FrameError {
    Protocol,
    TooLong,
    Io(io::Error),
}

impl From<io::Error> for FrameError {
    fn from(e: io::Error) -> Self {
        Self::Io(e)
    }
}

impl fmt::Display for FrameError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Protocol => f.write_str("invalid WebSocket frame"),
            Self::TooLong => f.write_str("frame limit"),
            Self::Io(e) => fmt::Display::fmt(e, f),
        }
    }
}

impl std::error::Error for FrameError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Io(e) => Some(e),
            _ => None,
        }
    }
}

/// Read one masked client frame. Each endpoint decides which opcodes and
/// fragmentation sequences to accept. Discard the stream on cancellation or
/// error, since only part of a frame may have been consumed.
pub async fn read_frame<R: AsyncRead + Unpin + ?Sized>(
    r: &mut R,
    limit: usize,
) -> Result<Frame, FrameError> {
    let mut header = [0; 2];
    r.read_exact(&mut header).await?;
    let fin = header[0] & 0x80 != 0;
    let op = header[0] & 15;
    if header[0] & 0x70 != 0 || header[1] & 0x80 == 0 || op >= CLOSE && !fin {
        return Err(FrameError::Protocol);
    }
    let (length, min) = match header[1] & 127 {
        126 => (u64::from(r.read_u16().await?), 126),
        127 => (r.read_u64().await?, 1 << 16),
        n => (u64::from(n), 0),
    };
    if length < min {
        return Err(FrameError::Protocol);
    }
    if length > limit as u64 || op >= CLOSE && length > 125 {
        return Err(FrameError::TooLong);
    }
    let mut mask = [0; 4];
    r.read_exact(&mut mask).await?;
    let size = length as usize;
    let mut data = Vec::new();
    data.try_reserve_exact(size)
        .map_err(|_| FrameError::TooLong)?;
    data.resize(size, 0);
    r.read_exact(&mut data).await?;
    for (i, byte) in data.iter_mut().enumerate() {
        *byte ^= mask[i % 4];
    }
    Ok(Frame { fin, op, data })
}

/// Write one unmasked final frame. The endpoint serializes writes, applies
/// its deadline and closes the stream if the write is interrupted.
pub async fn write_frame<W: AsyncWrite + Unpin + ?Sized>(
    w: &mut W,
    op: u8,
    data: &[u8],
) -> io::Result<()> {
    let mut header = [0; 10];
    header[0] = 0x80 | op;
    let end = match data.len() {
        n @ 0..=125 => {
            header[1] = n as u8;
            2
        }
        n @ 126..=65535 => {
            header[1] = 126;
            header[2..4].copy_from_slice(&(n as u16).to_be_bytes());
            4
        }
        n => {
            header[1] = 127;
            header[2..10].copy_from_slice(&(n as u64).to_be_bytes());
            10
        }
    };
    // In one piece: a header alone would wait for the other side's TCP to
    // acknowledge it before the data follows.
    w.write_all(&[&header[..end], data].concat()).await
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::task::{Context, Poll, Waker};

    // In-memory slices are always ready. Check the stream position, which
    // cannot be observed by the HTTP client after a failed frame.
    fn read(bytes: &mut &[u8], limit: usize) -> Result<Frame, FrameError> {
        let mut cx = Context::from_waker(Waker::noop());
        match std::pin::pin!(read_frame(bytes, limit))
            .as_mut()
            .poll(&mut cx)
        {
            Poll::Ready(result) => result,
            Poll::Pending => panic!("unexpected wait on slice reader"),
        }
    }

    #[test]
    fn reject_before_consuming_mask_or_body() {
        let mut too_large = &[0x82, 0xfe, 0x2e, 0xe1, 1, 2, 3, 4][..];
        assert!(matches!(
            read(&mut too_large, 12000),
            Err(FrameError::TooLong)
        ));
        assert_eq!(too_large, &[1, 2, 3, 4]);
        let mut control = &[0x89, 0xfe, 0, 126, 1, 2, 3, 4][..];
        assert!(matches!(
            read(&mut control, 12000),
            Err(FrameError::TooLong)
        ));
        assert_eq!(control, &[1, 2, 3, 4]);
        let mut nonminimal = &[0x81, 0xff, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 1, 2, 3, 4][..];
        assert!(matches!(
            read(&mut nonminimal, 65536),
            Err(FrameError::Protocol)
        ));
        assert_eq!(nonminimal, &[1, 2, 3, 4]);
    }

    #[test]
    fn control_between_fragments_preserves_stream_boundaries() {
        let mut stream = &[
            0x02, 0x82, 1, 2, 3, 4, 0x40, 0x40, 0x89, 0x80, 5, 6, 7, 8, 0x80, 0x81, 9, 10, 11, 12,
            0x4a,
        ][..];
        let first = read(&mut stream, 2).unwrap();
        assert!(!first.fin);
        assert_eq!(first.op, BINARY);
        assert_eq!(first.data, b"AB");
        let probe = read(&mut stream, 2).unwrap();
        assert_eq!(probe.op, PING);
        assert!(probe.data.is_empty());
        let last = read(&mut stream, 2).unwrap();
        assert!(last.fin);
        assert_eq!(last.op, CONTINUATION);
        assert_eq!(last.data, b"C");
        assert!(stream.is_empty());
    }
}
