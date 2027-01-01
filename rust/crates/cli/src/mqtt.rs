//! Serve one MQTT connection over WebSocket. One task reads it and answers its
//! packets while the other sends the messages that wait for it.
use std::{pin::pin, sync::Arc, time::Duration};
use tenka_sim_wire::websocket::{self as frames, FrameError};
use tenka_simulator::{
    NativeHost, Simulator,
    mqtt::{
        self, Caller, Client, End, LIFETIME, Line, MAX_FRAME, Message, Opened, Packet, Step, Then,
        WAIT,
    },
};
use tokio::{
    io::{AsyncRead, AsyncWrite, AsyncWriteExt, BufReader},
    sync::Mutex,
    time::{Instant, timeout, timeout_at},
};

type Engine = Simulator<NativeHost>;

pub async fn serve(engine: Arc<Engine>, opened: Opened) {
    let Some((upgrade, line)) = opened.take() else {
        return;
    };
    let line = Arc::new(line);
    let connected = tokio::select! {
        connected = upgrade.within(WAIT) => connected,
        _ = line.client().ending() => return,
    };
    let Ok(socket) = connected else {
        return;
    };
    let (input, output) = tokio::io::split(socket);
    let out = Out {
        client: line.client(),
        to: Mutex::new(Writer {
            to: output,
            torn: false,
        }),
    };
    let session = Session {
        engine: &engine,
        line: &line,
        out: &out,
    };
    let mut input = Input {
        out: &out,
        from: BufReader::new(input),
        frame: Vec::new(),
        read: 0,
        fragmented: false,
    };
    let mut will = None;
    let reading = async {
        let Err(end) = session.read(&mut input, &mut will).await;
        line.client().end(end);
    };
    let sending = async {
        if let Err(end) = session.send().await {
            line.client().end(end);
        }
    };
    let both = async { tokio::join!(reading, sending) };
    {
        let mut both = pin!(both);
        if timeout(LIFETIME, &mut both).await.is_err() {
            line.client().end(End::LIFETIME);
            both.await;
        }
    }
    let end = line.client().ending().await;
    out.close(&end).await;
    if let Some(will) = will.filter(|_| !end.quiet) {
        let _ = act(&engine, &line, move |caller| {
            mqtt::will(caller, will);
            Ok(())
        })
        .await;
    }
}

/// Decide in the database without holding up the other connections.
async fn act<T: Send + 'static>(
    engine: &Arc<Engine>,
    line: &Arc<Line>,
    act: impl FnOnce(&mut Caller<'_>) -> Result<T, End> + Send + 'static,
) -> Result<T, End> {
    let (engine, line) = (engine.clone(), line.clone());
    tokio::task::spawn_blocking(move || engine.act_for(&line, act))
        .await
        .unwrap_or(Err(End::STATE))
}

/// Use the socket until the connection is to end or the peer takes too long.
async fn until<T>(
    client: &Client,
    deadline: Instant,
    work: impl Future<Output = Result<T, End>>,
) -> Result<T, End> {
    tokio::select! {
        biased;
        end = client.ending() => Err(end),
        done = timeout_at(deadline, work) => done.unwrap_or(Err(End::LATE)),
    }
}

struct Session<'a, W> {
    engine: &'a Arc<Engine>,
    line: &'a Arc<Line>,
    out: &'a Out<'a, W>,
}

impl<W: AsyncWrite + Unpin> Session<'_, W> {
    /// Answer the packets of the client until its connection ends.
    async fn read<R: AsyncRead + Unpin>(
        &self,
        input: &mut Input<'_, R, W>,
        will: &mut Option<Message>,
    ) -> Result<std::convert::Infallible, End> {
        let first = input.packet(WAIT).await?;
        let connect = match mqtt::connect(&first) {
            Ok(connect) => connect,
            Err(step) => return Err(self.finish(step).await),
        };
        let (connect, entered) = act(self.engine, self.line, move |caller| {
            let entered = mqtt::enter(caller, &connect);
            Ok((connect, entered))
        })
        .await?;
        if let Err(step) = entered {
            return Err(self.finish(step).await);
        }
        let idle = connect.idle();
        *will = connect.will;
        let id: Arc<str> = connect.id.into();
        if let Some(former) = self.line.seat.join(&id) {
            former.served().await;
        }
        self.out
            .send(frames::BINARY, &Step::connected().answer)
            .await?;
        loop {
            let packet = input.packet(idle).await?;
            let (id, line) = (id.clone(), self.line.clone());
            let step = act(self.engine, self.line, move |caller| {
                let seat = &line.seat;
                mqtt::receive(caller, seat.broker(), seat.client(), &id, &packet)
            })
            .await?;
            if !step.answer.is_empty() {
                self.out.send(frames::BINARY, &step.answer).await?;
            }
            match step.then {
                Then::Read => {}
                Then::End(end) => return Err(end),
                Then::Retained(filters) if filters.is_empty() => {}
                Then::Retained(filters) => {
                    let client = self.line.client().clone();
                    act(self.engine, self.line, move |caller| {
                        filters.iter().try_for_each(|(filter, qos)| {
                            mqtt::retained(caller, &client, filter, *qos)
                        })
                    })
                    .await?;
                }
            }
        }
    }

    /// Give the last answer and why the connection ends.
    async fn finish(&self, step: Step) -> End {
        if !step.answer.is_empty()
            && let Err(end) = self.out.send(frames::BINARY, &step.answer).await
        {
            return end;
        }
        match step.then {
            Then::End(end) => end,
            _ => End::STATE,
        }
    }

    /// Send the messages that wait until the connection ends. One that the
    /// client may no longer receive is skipped.
    async fn send(&self) -> Result<(), End> {
        while let Some((message, id)) = self.line.client().next().await {
            let packet = act(self.engine, self.line, move |caller| {
                mqtt::delivery(caller, &message, id)
            })
            .await?;
            match packet {
                Some(packet) => self.out.send(frames::BINARY, &packet).await?,
                None => self.line.client().acknowledged(id),
            }
        }
        Ok(())
    }
}

struct Writer<W> {
    to: W,
    /// A frame was sent in part, so no other can follow.
    torn: bool,
}

struct Out<'a, W> {
    client: &'a Client,
    to: Mutex<Writer<W>>,
}

impl<W: AsyncWrite + Unpin> Out<'_, W> {
    async fn send(&self, op: u8, data: &[u8]) -> Result<(), End> {
        let mut out = self.to.lock().await;
        let Writer { to, torn } = &mut *out;
        until(self.client, Instant::now() + WAIT, async {
            *torn = true;
            let written = async {
                frames::write_frame(to, op, data).await?;
                to.flush().await
            };
            written.await.map_err(|_| End::CLOSED)?;
            *torn = false;
            Ok(())
        })
        .await
    }

    /// Tell the peer why its connection ends, if it still listens.
    async fn close(&self, end: &End) {
        let mut out = self.to.lock().await;
        let mut data = end.code.to_be_bytes().to_vec();
        let reason = &end.reason;
        data.extend_from_slice(reason[..reason.floor_char_boundary(120)].as_bytes());
        let _ = timeout(Duration::from_secs(1), async {
            if !out.torn {
                frames::write_frame(&mut out.to, frames::CLOSE, &data).await?;
            }
            out.to.shutdown().await
        })
        .await;
    }
}

/// The byte stream of the packets, which need not align with the frames.
struct Input<'a, R, W> {
    out: &'a Out<'a, W>,
    from: R,
    frame: Vec<u8>,
    /// The bytes of the frame that were read.
    read: usize,
    fragmented: bool,
}

impl<R: AsyncRead + Unpin, W: AsyncWrite + Unpin> Input<'_, R, W> {
    /// Read one packet, which must come in this time.
    async fn packet(&mut self, idle: Duration) -> Result<Packet, End> {
        let client = self.out.client;
        until(client, Instant::now() + idle, async {
            let first = self.byte().await?;
            let mut digits = Vec::new();
            let size = loop {
                digits.push(self.byte().await?);
                if let Some(size) = mqtt::size(&digits)? {
                    break size;
                }
            };
            let mut body = Vec::new();
            while body.len() < size {
                let part = self.part(size - body.len()).await?;
                body.extend_from_slice(part);
            }
            Ok(Packet::new(first, body))
        })
        .await
    }

    async fn byte(&mut self) -> Result<u8, End> {
        Ok(self.part(1).await?[0])
    }

    /// At least one and at most `limit` bytes.
    async fn part(&mut self, limit: usize) -> Result<&[u8], End> {
        while self.read == self.frame.len() {
            let frame = frames::read_frame(&mut self.from, MAX_FRAME)
                .await
                .map_err(|error| match error {
                    FrameError::Protocol => End::FRAME,
                    FrameError::TooLong => End::LONG_FRAME,
                    FrameError::Io(_) => End::CLOSED,
                })?;
            match frame.op {
                frames::PING => self.out.send(frames::PONG, &frame.data).await?,
                frames::CLOSE => return Err(End::CLOSED),
                frames::PONG => {}
                frames::BINARY if !self.fragmented => self.take(frame),
                frames::CONTINUATION if self.fragmented => self.take(frame),
                _ => return Err(End::KIND),
            }
        }
        let end = self.frame.len().min(self.read + limit);
        let part = &self.frame[self.read..end];
        self.read = end;
        Ok(part)
    }

    fn take(&mut self, frame: frames::Frame) {
        self.fragmented = !frame.fin;
        self.frame = frame.data;
        self.read = 0;
    }
}
