//! What the page of a terminal and the simulator say to each other: one JSON
//! object in each text frame. The page sends `open`, `input` and `resize`, and
//! gets `ready` and `output`. What comes before `ready` was there before it.
use crate::cloudshell::Opening;
use base64::{Engine as _, engine::general_purpose::STANDARD};
use std::{collections::BTreeMap, future::Future, time::Duration};
use tenka_sim_aws::{
    cloudshell,
    ssm::sessions::{Caller, Channel, Sessions},
};
use tenka_sim_guest::{battle::instance::sessions::Provider, qga::Context};
use tenka_sim_wire::{
    local::terminal_document,
    websocket::{PING, PONG, TEXT, read_frame, write_frame},
};
use tokio::{
    io::{AsyncRead, AsyncWrite, ReadHalf, WriteHalf, split},
    sync::Mutex,
    time::timeout,
};

const FRAME: usize = 12_000;
const DATA: usize = 8192;
pub(super) const OPENING: Duration = Duration::from_secs(10);
const WRITE: Duration = Duration::from_secs(5);
/// Somebody who only watches the output types nothing, and a browser answers
/// pings by itself. So the silence of a page that is gone ends the channel,
/// and a pause of its user does not.
pub(super) const IDLE: Duration = Duration::from_secs(60);
const PINGS: Duration = Duration::from_secs(20);

/// Why the channel ends. The page sees only that it ended.
pub(super) struct Ended;
pub(super) type Result<T> = std::result::Result<T, Ended>;

#[derive(Debug, PartialEq, Eq)]
enum Message {
    Open {
        token: String,
    },
    /// The same for CloudShell, where the sign-in of the page says enough.
    Visit {
        rows: u16,
        cols: u16,
    },
    Input(Vec<u8>),
    Resize {
        rows: u16,
        cols: u16,
    },
}

fn message(raw: &[u8]) -> Option<Message> {
    let document = terminal_document(raw)?;
    let fields: BTreeMap<String, serde_json::Value> = serde_json::from_slice(&document).ok()?;
    let (mut kind, mut token, mut data, mut rows, mut cols) = (None, None, None, None, None);
    let text = |v: serde_json::Value| v.as_str().map(str::to_owned);
    let size = |v: serde_json::Value| v.as_u64().and_then(|n| u16::try_from(n).ok());
    for (key, value) in fields {
        match key.to_ascii_lowercase().as_str() {
            "type" => kind = Some(text(value)?),
            "token" => token = Some(text(value)?),
            "data" => data = Some(text(value)?),
            "rows" => rows = Some(size(value)?),
            "cols" => cols = Some(size(value)?),
            _ => return None,
        }
    }
    let fits = |rows, cols| (1..=300).contains(&rows) && (1..=500).contains(&cols);
    match (kind?.as_str(), token, data, rows, cols) {
        ("open", token, None, Some(rows), Some(cols))
            if token.as_deref().is_none_or(str::is_empty) && fits(rows, cols) =>
        {
            Some(Message::Visit { rows, cols })
        }
        ("open", Some(token), None, None, None) if (16..=4096).contains(&token.len()) => {
            Some(Message::Open { token })
        }
        ("input", None, Some(data), None, None) => STANDARD
            .decode(data)
            .ok()
            .filter(|bytes| bytes.len() <= DATA)
            .map(Message::Input),
        ("resize", None, None, Some(rows), Some(cols)) if fits(rows, cols) => {
            Some(Message::Resize { rows, cols })
        }
        _ => None,
    }
}

pub(super) struct Writer<S>(pub(super) Mutex<WriteHalf<S>>);
impl<S: AsyncWrite> Writer<S> {
    pub(super) async fn frame(&self, op: u8, data: &[u8]) -> Result<()> {
        let mut socket = self.0.lock().await;
        match timeout(WRITE, write_frame(&mut *socket, op, data)).await {
            Ok(Ok(())) => Ok(()),
            _ => Err(Ended),
        }
    }
    async fn say(&self, value: serde_json::Value) -> Result<()> {
        self.frame(TEXT, value.to_string().as_bytes()).await
    }
    async fn output(&self, data: &[u8]) -> Result<()> {
        for part in data.chunks(DATA) {
            let data = STANDARD.encode(part);
            let output = serde_json::json!({"type": "output", "data": data});
            self.say(output).await?;
        }
        Ok(())
    }
}

pub(super) struct Reader<S>(pub(super) ReadHalf<S>);
impl<S: AsyncRead + AsyncWrite> Reader<S> {
    /// The next message. Every whole frame shows that its sender is there.
    async fn next(&mut self, writer: &Writer<S>, idle: Duration) -> Result<Message> {
        let text = self.data(writer, idle, &[TEXT]).await?;
        message(&text).ok_or(Ended)
    }
    pub(super) async fn data(
        &mut self,
        writer: &Writer<S>,
        idle: Duration,
        kinds: &[u8],
    ) -> Result<Vec<u8>> {
        loop {
            let frame = match timeout(idle, read_frame(&mut self.0, FRAME)).await {
                Ok(Ok(frame)) if frame.fin => frame,
                _ => return Err(Ended),
            };
            match frame.op {
                op if kinds.contains(&op) => return Ok(frame.data),
                PING => writer.frame(PONG, &frame.data).await?,
                PONG => {}
                _ => return Err(Ended),
            }
        }
    }
}

/// The shell at the other end.
trait Shell {
    fn input(&self, data: &[u8]) -> impl Future<Output = Result<()>> + Send;
    fn resize(&self, rows: u16, cols: u16) -> impl Future<Output = Result<()>> + Send;
    fn next(&self) -> impl Future<Output = Result<Option<Vec<u8>>>> + Send;
}
impl<P: Provider> Shell for Channel<P> {
    async fn input(&self, data: &[u8]) -> Result<()> {
        self.input(data).await.map_err(|_| Ended)
    }
    async fn resize(&self, rows: u16, cols: u16) -> Result<()> {
        self.resize(rows, cols).await.map_err(|_| Ended)
    }
    async fn next(&self) -> Result<Option<Vec<u8>>> {
        self.next().await.map_err(|_| Ended)
    }
}
impl Shell for cloudshell::Channel {
    async fn input(&self, data: &[u8]) -> Result<()> {
        self.input(data).await.map_err(|_| Ended)
    }
    async fn resize(&self, rows: u16, cols: u16) -> Result<()> {
        self.resize(rows, cols).await.map_err(|_| Ended)
    }
    async fn next(&self) -> Result<Option<Vec<u8>>> {
        self.next().await.map_err(|_| Ended)
    }
}

/// Shows the shell of CloudShell. `ctx` ends with the sign-in of the page.
pub(in crate::vm) async fn visit<S>(socket: S, ctx: &Context, opening: Opening)
where
    S: AsyncRead + AsyncWrite,
{
    let (read, write) = split(socket);
    let (mut reader, writer) = (Reader(read), Writer(Mutex::new(write)));
    let first = timeout(OPENING, reader.next(&writer, OPENING)).await;
    let Ok(Ok(Message::Visit { rows, cols })) = first else {
        return;
    };
    let Ok(channel) = opening.attach(ctx, "", rows, cols).await else {
        return;
    };
    if writer.output(&channel.shown()).await.is_ok() {
        talk(&mut reader, &writer, &channel, ctx).await;
    }
}

pub(super) async fn converse<S, P>(
    socket: S,
    store: &std::sync::Arc<Sessions<P>>,
    caller: &Caller,
    id: &str,
) where
    S: AsyncRead + AsyncWrite,
    P: Provider,
{
    let (read, write) = split(socket);
    let (mut reader, writer) = (Reader(read), Writer(Mutex::new(write)));
    let opening = timeout(OPENING, reader.next(&writer, OPENING)).await;
    let Ok(Ok(Message::Open { token })) = opening else {
        return;
    };
    let Ok(channel) = store.channel(caller, id, &token).await else {
        return;
    };
    talk(&mut reader, &writer, &channel, channel.context()).await;
}

async fn talk<S: AsyncRead + AsyncWrite>(
    reader: &mut Reader<S>,
    writer: &Writer<S>,
    shell: &impl Shell,
    ctx: &Context,
) {
    let ready = serde_json::json!({"type": "ready"});
    if writer.say(ready).await.is_err() {
        return;
    }
    tokio::select! {
        _ = ctx.cancelled() => {}
        _ = typed(reader, writer, shell) => {}
        _ = printed(writer, shell) => {}
        _ = pinged(writer) => {}
    }
}

async fn typed<S: AsyncRead + AsyncWrite>(
    reader: &mut Reader<S>,
    writer: &Writer<S>,
    shell: &impl Shell,
) -> Result<()> {
    loop {
        match reader.next(writer, IDLE).await? {
            Message::Input(data) => shell.input(&data).await?,
            Message::Resize { rows, cols } => shell.resize(rows, cols).await?,
            Message::Open { .. } | Message::Visit { .. } => return Err(Ended),
        }
    }
}

async fn printed<S: AsyncWrite>(writer: &Writer<S>, shell: &impl Shell) -> Result<()> {
    while let Some(data) = shell.next().await? {
        writer.output(&data).await?;
    }
    Ok(())
}

pub(super) async fn pinged<S: AsyncWrite>(writer: &Writer<S>) -> Result<()> {
    loop {
        tokio::time::sleep(PINGS).await;
        writer.frame(PING, &[]).await?;
    }
}

#[test]
fn only_exact_messages_reach_the_shell() {
    let token = "a".repeat(64);
    assert_eq!(
        message(format!(r#"{{"type":"open","token":"{token}"}}"#).as_bytes()),
        Some(Message::Open { token })
    );
    assert_eq!(
        message(br#"{"type":"input","data":"bHM="}"#),
        Some(Message::Input(b"ls".to_vec()))
    );
    assert_eq!(
        message(br#"{"type":"resize","rows":24,"cols":80}"#),
        Some(Message::Resize { rows: 24, cols: 80 })
    );
    assert_eq!(
        message(br#"{"type":"open","rows":24,"cols":80}"#),
        Some(Message::Visit { rows: 24, cols: 80 })
    );
    for refused in [
        &br#"{"type":"open","token":"short"}"#[..],
        br#"{"type":"input","data":"bHM"}"#,
        br#"{"type":"input","data":"bHM=","rows":1}"#,
        br#"{"type":"input","data":"bHM=","Data":"bHM="}"#,
        br#"{"type":"open","token":"short","rows":24,"cols":80}"#,
        br#"{"type":"resize","rows":0,"cols":80}"#,
        br#"{"type":"resize","rows":24,"cols":501}"#,
        br#"{"type":"run","data":"bHM="}"#,
        br#"["input"]"#,
    ] {
        assert_eq!(message(refused), None);
    }
}
