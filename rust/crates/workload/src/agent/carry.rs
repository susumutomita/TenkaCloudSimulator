//! One connection of a container. It ends when the container or the target
//! closes it, or with the container.
use super::Shared;
use crate::service::{Stream, Target};
use std::sync::Arc;
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    sync::mpsc,
    task::AbortHandle,
};

/// The bytes for the target, and nothing at their end.
type Part = Option<Vec<u8>>;

pub(super) struct Connection {
    queue: mpsc::Sender<Part>,
    task: AbortHandle,
}

impl Connection {
    pub(super) fn queue(&self) -> mpsc::Sender<Part> {
        self.queue.clone()
    }
    pub(super) fn end(self) {
        self.task.abort();
    }
}

pub(super) fn connect(shared: &Arc<Shared>, id: u32, target: Target) {
    let (queue, parts) = mpsc::channel(256);
    let owner = shared.clone();
    // The task takes the same lock before it removes itself.
    let mut table = shared.table();
    if table.closed {
        return;
    }
    let task = tokio::spawn(async move {
        if let Ok(stream) = target.open().await {
            carry(&owner, id, stream, parts).await;
        }
        owner.table().connections.remove(&id);
        let _ = owner.send(id, b'z', &[]).await;
    })
    .abort_handle();
    table.connections.insert(id, Connection { queue, task });
}

async fn carry(shared: &Shared, id: u32, stream: Box<dyn Stream>, mut parts: mpsc::Receiver<Part>) {
    let (mut reader, mut writer) = tokio::io::split(stream);
    let read = async {
        let mut buffer = vec![0; 32 << 10];
        while let Ok(n @ 1..) = reader.read(&mut buffer).await {
            if shared.send(id, b'd', &[&buffer[..n]]).await.is_err() {
                return;
            }
        }
        if shared.send(id, b'e', &[]).await.is_ok() {
            // The container tells when it has closed its side as well.
            std::future::pending::<()>().await;
        }
    };
    let write = async {
        while let Some(part) = parts.recv().await {
            match part {
                Some(data) => {
                    if writer.write_all(&data).await.is_err() || writer.flush().await.is_err() {
                        return;
                    }
                }
                None => {
                    let _ = writer.shutdown().await;
                }
            }
        }
    };
    tokio::select! {
        () = read => {}
        () = write => {}
    }
}
