//! Streams what the engine writes to a reader on a thread of its own.
use crate::failure::Result;
use std::{
    io::{self, Read},
    process::Stdio,
};
use tokio::{io::AsyncReadExt, process::Command, sync::mpsc};

/// The reader's side of the stream. It ends with an error if the stream is
/// dropped before its end.
struct Pipe {
    chunks: mpsc::Receiver<Option<Vec<u8>>>,
    rest: io::Cursor<Vec<u8>>,
    ended: bool,
}

impl Read for Pipe {
    fn read(&mut self, buffer: &mut [u8]) -> io::Result<usize> {
        loop {
            let n = Read::read(&mut self.rest, buffer)?;
            if n != 0 || buffer.is_empty() || self.ended {
                return Ok(n);
            }
            match self.chunks.blocking_recv() {
                Some(Some(chunk)) => self.rest = io::Cursor::new(chunk),
                Some(None) => self.ended = true,
                None => return Err(io::ErrorKind::BrokenPipe.into()),
            }
        }
    }
}

/// Read the output of a command. An engine that fails may still have written a
/// whole archive, so its exit status counts.
pub async fn read<T: Send + 'static>(
    mut command: Command,
    read: impl FnOnce(&mut dyn Read) -> Result<T> + Send + 'static,
) -> Result<T> {
    command.stdout(Stdio::piped());
    let Ok(mut child) = command.spawn() else {
        return Err("the container engine does not start".into());
    };
    let (chunks, received) = mpsc::channel(4);
    let mut pipe = Pipe {
        chunks: received,
        rest: io::Cursor::default(),
        ended: false,
    };
    let reader = tokio::task::spawn_blocking(move || read(&mut pipe));
    if let Some(mut stdout) = child.stdout.take() {
        let mut listening = true;
        loop {
            let mut chunk = vec![0; 64 << 10];
            match stdout.read(&mut chunk).await {
                Ok(n @ 1..) => {
                    chunk.truncate(n);
                    // A reader that has enough does not end the engine.
                    listening = listening && chunks.send(Some(chunk)).await.is_ok();
                }
                _ => break,
            }
        }
    }
    let _ = chunks.send(None).await;
    let status = child.wait().await;
    let result = reader.await.map_err(|e| e.to_string())??;
    if !status.is_ok_and(|status| status.success()) {
        return Err("the container engine cannot read the files of the build".into());
    }
    Ok(result)
}
