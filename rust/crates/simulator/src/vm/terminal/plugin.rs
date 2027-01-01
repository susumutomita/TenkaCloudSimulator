//! The data channel between a session and session-manager-plugin, as AWS
//! publishes it in the source of that client:
//! https://github.com/aws/session-manager-plugin/tree/51c5a46755fc4c41e13e7fe30e0cc94008973c24/src
use super::page::{Ended, IDLE, OPENING, Reader, Result, Writer, pinged};
use crate::NativeHost;
use std::{future::Future, pin::Pin, sync::Arc, time::Duration};
use tenka_sim_aws::ssm::{
    channel::{Connection, Input, opening},
    sessions::{self, Caller, Channel, Sessions},
};
use tenka_sim_guest::battle::instance::sessions::Provider;
use tenka_sim_wire::websocket::{BINARY, TEXT};
use tokio::{
    io::{AsyncRead, AsyncWrite, split},
    sync::{Mutex, mpsc},
    time::{Instant, sleep_until, timeout},
};

/// The connection before this one ends when the client resumes its session.
const TAKEOVER: Duration = Duration::from_secs(5);

type Work<'a, T> = Pin<Box<dyn Future<Output = sessions::Result<T>> + Send + 'a>>;
/// Waits for it, or for ever while there is none.
async fn of<T>(work: &mut Option<Work<'_, T>>) -> sessions::Result<T> {
    let done = match work {
        Some(work) => work.await,
        None => std::future::pending().await,
    };
    *work = None;
    done
}

pub(super) async fn converse<S, P>(socket: S, store: &Arc<Sessions<P>>, caller: &Caller, id: &str)
where
    S: AsyncRead + AsyncWrite,
    P: Provider,
{
    let (read, write) = split(socket);
    let (mut reader, writer) = (Reader(read), Writer(Mutex::new(write)));
    let greeting = Instant::now() + OPENING;
    let Ok(opening) = reader.data(&writer, OPENING, &[TEXT, BINARY]).await else {
        return;
    };
    let Some(token) = opening::decode(&opening) else {
        return;
    };
    let Ok(channel) = store.channel(caller, id, &token).await else {
        return;
    };
    let Ok(mut stream) = timeout(TAKEOVER, channel.stream().lock()).await else {
        return;
    };
    let host = NativeHost::default();
    let Ok(connection) = stream.connect(&host) else {
        return;
    };
    let (heard, mut next) = mpsc::channel(1);
    let reading = async {
        // A frame is read as a whole, so this never stops in the middle.
        while let Ok(frame) = reader.data(&writer, IDLE, &[TEXT, BINARY]).await {
            if heard.send(frame).await.is_err() {
                break;
            }
        }
    };
    tokio::select! {
        _ = reading => {}
        _ = pinged(&writer) => {}
        _ = speak(&writer, &channel, connection, &host, &mut next, greeting, id) => {}
    }
}

async fn speak<S: AsyncWrite, P: Provider>(
    writer: &Writer<S>,
    channel: &Channel<P>,
    mut connection: Connection<'_>,
    host: &NativeHost,
    next: &mut mpsc::Receiver<Vec<u8>>,
    greeting: Instant,
    id: &str,
) -> Result<()> {
    let bad = |_: anyhow::Error| Ended;
    let send = async |frames: &[Vec<u8>]| {
        for frame in frames {
            writer.frame(BINARY, frame).await?;
        }
        Ok::<_, Ended>(())
    };
    send(connection.initial()).await?;
    let mut typing: Option<Work<'_, ()>> = None;
    let mut printing: Option<Work<'_, Option<Vec<u8>>>> = None;
    let mut again = greeting;
    loop {
        if connection.resumable() {
            send(&connection.begin_resume(host).map_err(bad)?).await?;
            again = Instant::now() + connection.delay();
        }
        if connection.confirmed() && printing.is_none() {
            printing = Some(Box::pin(channel.next()));
        }
        tokio::select! {
            _ = channel.context().cancelled() => break,
            // What comes after an input waits until the shell has it.
            frame = next.recv(), if typing.is_none() => {
                let action = connection.receive(host, &frame.ok_or(Ended)?).map_err(bad)?;
                if !action.frames.is_empty() {
                    send(&action.frames).await?;
                    again = Instant::now() + connection.delay();
                }
                typing = action.input.map(|input| -> Work<'_, ()> {
                    match input {
                        Input::Text(data) => Box::pin(async move { channel.input(&data).await }),
                        Input::Size(rows, cols) => Box::pin(channel.resize(rows, cols)),
                    }
                });
            }
            // An input that did not reach the shell stays unconfirmed. The
            // client sends it again on its next connection.
            done = of(&mut typing) => {
                done.map_err(|_| Ended)?;
                if let Some(answer) = connection.handled() {
                    writer.frame(BINARY, &answer).await?;
                }
            }
            printed = of(&mut printing) => {
                let Ok(Some(data)) = printed else {
                    break;
                };
                let frame = connection.output(host, &data).map_err(bad)?;
                writer.frame(BINARY, &frame).await?;
                again = Instant::now() + connection.delay();
            }
            _ = sleep_until(again), if connection.confirming() => {
                send(connection.retry(host).map_err(bad)?).await?;
                again = Instant::now() + connection.delay();
            }
            // It did not answer the greeting.
            _ = sleep_until(greeting), if connection.greeting() => return Err(Ended),
        }
    }
    let end = connection.ended(host, id).map_err(bad)?;
    writer.frame(BINARY, &end).await
}
