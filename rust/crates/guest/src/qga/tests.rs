//! Simulated peers only. Requests are inspected as data and never executed.
use super::*;
use base64::{Engine, engine::general_purpose::STANDARD};
use tokio::io::{AsyncBufReadExt, AsyncReadExt, BufReader, DuplexStream, duplex};

const SYNC: &[u8] =
    b"\xff{\"execute\":\"guest-sync-delimited\",\"arguments\":{\"id\":42},\"id\":1}\n";
const ECHO: &[u8] = b"\xff{\"return\":42,\"id\":1}\n";
const REJECT: &str = r#""error":{"class":"GenericError","desc":"refused"}"#;

fn entropy(bytes: &mut [u8; 8]) -> io::Result<()> {
    *bytes = ((1_u64 << 63) | 42).to_be_bytes();
    Ok(())
}

fn sample() -> Command {
    Command {
        path: "sample".into(),
        args: vec!["<&>".into(), "".into()],
        stdin: vec![0, 1, 255],
    }
}

struct Peer(BufReader<DuplexStream>, i64);

impl Peer {
    async fn request(&mut self, pid: Option<i64>) {
        self.1 += 1;
        let id = self.1;
        let message = match pid {
            None => format!(
                r#"{{"execute":"guest-exec","arguments":{{"path":"sample","arg":["\u003c\u0026\u003e",""],"input-data":"AAH/","capture-output":true}},"id":{id}}}"#
            ),
            Some(pid) => format!(
                r#"{{"execute":"guest-exec-status","arguments":{{"pid":{pid}}},"id":{id}}}"#
            ),
        };
        let mut line = String::new();
        self.0.read_line(&mut line).await.unwrap();
        assert_eq!(line, message + "\n");
    }

    async fn reply(&mut self, pid: Option<i64>, data: &str) {
        self.request(pid).await;
        let response = format!("{{\"id\":{},{data}}}\n", self.1);
        self.0
            .get_mut()
            .write_all(response.as_bytes())
            .await
            .unwrap();
    }

    async fn closed(&mut self) {
        assert_eq!(self.0.read(&mut [0]).await.unwrap(), 0);
    }
}

async fn open(capacity: usize, prelude: &[u8]) -> (Client, Peer) {
    let (a, mut b) = duplex(capacity);
    let ctx = Context::default();
    let (client, ()) = tokio::join!(Client::new(&ctx, a, Options::default(), entropy), async {
        let mut data = vec![0; SYNC.len()];
        b.read_exact(&mut data).await.unwrap();
        assert_eq!(data, SYNC);
        b.write_all(prelude).await.unwrap();
        b.write_all(ECHO).await.unwrap();
    });
    (client.unwrap(), Peer(BufReader::new(b), 1))
}

async fn client() -> (Client, Peer) {
    open(MAX_REQUEST_BYTES, b"").await
}

async fn start(c: &Client, p: &mut Peer, pid: i64) -> Handle {
    let ctx = Context::default();
    let sample = sample();
    let reply = format!(r#""return":{{"pid":{pid}}}"#);
    let (result, ()) = tokio::join!(c.start_command(&ctx, &sample), p.reply(None, &reply));
    result.unwrap()
}

#[tokio::test]
async fn delimited_echo_discards_stale_ids_errors_and_nested_resets() {
    let stale = b"{\"return\":42,\"id\":1}\n\xffinvalid\n\xff{\"return\":42,\"id\":0}\n\xff{\"return\":-1,\"id\":1}\n\xff{\"broken\":\xff{\"id\":1,\"error\":{\"class\":\"Denied\",\"desc\":\"old\"}}\n\xff{";
    let (c, mut p) = open(4096, stale).await;
    start(&c, &mut p, 101).await;
    for data in [
        vec![0xff; MAX_SYNC_BYTES],
        [vec![0xff], vec![b'x'; MAX_FRAME_BYTES + 1]].concat(),
        ECHO[1..].to_vec(),
    ] {
        let (a, mut b) = duplex(MAX_SYNC_BYTES);
        b.write_all(&data).await.unwrap();
        b.shutdown().await.unwrap();
        let result = Client::new(&Context::default(), a, Options::default(), entropy).await;
        if data[0] == 0xff {
            assert!(matches!(result, Err(Error::Limit(_))));
        } else {
            assert!(matches!(result, Err(Error::Io(_))));
        }
    }
}

#[tokio::test]
async fn live_handles_are_scoped_and_reaped_even_when_pid_is_reused() {
    let (c, mut peer) = client().await;
    let (other, _peer) = client().await;
    let ctx = Context::default();
    for (key, value) in [("exitcode", i64::MIN), ("signal", i64::MAX)] {
        let handle = start(&c, &mut peer, 101).await;
        let copy = handle.clone();
        assert!(matches!(
            other.command_status(&ctx, &handle).await,
            Err(Error::InvalidHandle)
        ));
        let (running, ()) = tokio::join!(
            c.command_status(&ctx, &handle),
            peer.reply(Some(101), r#""return":{"exited":false}"#)
        );
        assert_eq!(running.unwrap(), Status::default());
        let data = format!(
            r#""return":{{"exited":true,"{key}":{value},"out-data":"YQ==","err-data":"AP8="}}"#
        );
        let (outcome, ()) = tokio::join!(
            c.command_status(&ctx, &handle),
            peer.reply(Some(101), &data)
        );
        let status = outcome.unwrap();
        assert!(status.exited);
        assert_eq!(status.exit_code, (key == "exitcode").then_some(value));
        assert_eq!(status.signal, (key == "signal").then_some(value));
        assert_eq!(status.stdout, b"a");
        assert_eq!(status.stderr, [0, 255]);
        assert!(matches!(
            c.command_status(&ctx, &copy).await,
            Err(Error::InvalidHandle)
        ));
    }
    start(&c, &mut peer, 101).await;
    let cmd = sample();
    let (duplicate, ()) = tokio::join!(
        c.start_command(&ctx, &cmd),
        peer.reply(None, r#""return":{"pid":101}"#)
    );
    assert!(matches!(duplicate, Err(Error::StartUncertain(_))));
    peer.closed().await;
    assert!(matches!(
        c.start_command(&ctx, &cmd).await,
        Err(Error::Closed)
    ));
}

#[tokio::test]
async fn admission_and_capacity_send_nothing() {
    let (c, mut peer) = client().await;
    let ctx = Context::default();
    for cmd in [
        Command::default(),
        Command {
            path: "a\0".into(),
            ..sample()
        },
        Command {
            path: "a".repeat(MAX_PATH_BYTES + 1),
            ..sample()
        },
        Command {
            args: vec![String::new(); MAX_ARGS + 1],
            ..sample()
        },
        Command {
            args: vec!["a".repeat(MAX_ARGUMENT_BYTES)],
            ..sample()
        },
        Command {
            stdin: vec![0; MAX_STDIN_BYTES + 1],
            ..sample()
        },
    ] {
        assert!(matches!(
            c.start_command(&ctx, &cmd).await,
            Err(Error::InvalidCommand)
        ));
    }
    let cmd = Command {
        path: "a".repeat(MAX_PATH_BYTES),
        args: vec!["a".repeat(MAX_ARGUMENT_BYTES - MAX_PATH_BYTES)],
        stdin: vec![0; MAX_STDIN_BYTES],
    };
    cmd.validate().unwrap();
    protocol::Request::Start(&cmd).encode(2).unwrap();
    let too_large = Command {
        args: vec!["<".repeat(MAX_ARGUMENT_BYTES - MAX_PATH_BYTES)],
        ..cmd
    };
    assert!(matches!(
        c.start_command(&ctx, &too_large).await,
        Err(Error::Limit("request"))
    ));
    peer.1 += 1; // serialization consumes an ID even though nothing was written
    let handle = start(&c, &mut peer, 1).await;
    for i in 2..=MAX_COMMANDS {
        start(&c, &mut peer, i as i64).await;
    }
    assert!(matches!(
        c.start_command(&ctx, &sample()).await,
        Err(Error::Capacity)
    ));
    let (result, ()) = tokio::join!(c.command_status(&ctx, &handle), peer.reply(Some(1), REJECT));
    assert!(matches!(result, Err(Error::Remote { .. })));
    assert!(matches!(
        c.command_status(&ctx, &handle).await,
        Err(Error::InvalidHandle)
    ));
    start(&c, &mut peer, 1).await;
}

#[tokio::test]
async fn rejected_start_and_truncated_output_leave_transport_usable() {
    let (c, mut peer) = client().await;
    let ctx = Context::default();
    let cmd = sample();
    let (result, ()) = tokio::join!(c.start_command(&ctx, &cmd), peer.reply(None, REJECT));
    assert!(matches!(result, Err(Error::Remote { .. })));
    let handle = start(&c, &mut peer, 9).await;
    let (truncated, ()) = tokio::join!(
        c.command_status(&ctx, &handle),
        peer.reply(
            Some(9),
            r#""return":{"exited":true,"signal":9,"out-truncated":true}"#
        )
    );
    assert!(matches!(truncated, Err(Error::OutputTruncated)));
    assert!(matches!(
        c.command_status(&ctx, &handle).await,
        Err(Error::InvalidHandle)
    ));
    start(&c, &mut peer, 9).await;
}

#[tokio::test]
async fn partial_write_lost_ack_and_id_exhaustion_never_replay() {
    let ctx = Context::default();
    let cmd = sample();
    let (c, mut peer) = open(SYNC.len(), b"").await;
    assert!(matches!(
        c.start_command(&ctx, &cmd).await,
        Err(Error::StartUncertain(_))
    ));
    let mut sent = Vec::new();
    peer.0.read_to_end(&mut sent).await.unwrap();
    assert_eq!(sent.len(), SYNC.len());
    let (c, mut peer) = client().await;
    let (result, ()) = tokio::join!(c.start_command(&ctx, &cmd), async move {
        peer.request(None).await;
    });
    assert!(matches!(result, Err(Error::StartUncertain(_))));
    let (c, mut peer) = client().await;
    c.state.lock().await.id = i64::MAX;
    assert!(matches!(
        c.start_command(&ctx, &cmd).await,
        Err(Error::Limit(_))
    ));
    peer.closed().await;
}

#[tokio::test]
async fn deadlines_include_queuing_and_cancellation_is_not_guest_exit() {
    let (c, mut peer) = client().await;
    let ctx = Context::default();
    let cmd = sample();
    let child = ctx.child(Instant::now() + Duration::from_secs(1));
    let (result, ()) = tokio::join!(c.start_command(&child, &cmd), async {
        peer.request(None).await;
        let queued = Context::until(Instant::now() + Duration::from_millis(5));
        assert!(matches!(
            c.start_command(&queued, &cmd).await,
            Err(Error::Deadline)
        ));
        ctx.cancel();
    });
    assert!(matches!(result,Err(Error::StartUncertain(e)) if matches!(*e, Error::Cancelled)));
    peer.closed().await;
    let (c, mut peer) = client().await;
    let handle = start(&c, &mut peer, 1).await;
    let deadline = Context::until(Instant::now() + Duration::from_millis(20));
    let (result, ()) = tokio::join!(c.command_status(&deadline, &handle), peer.request(Some(1)));
    assert!(matches!(result, Err(Error::Deadline)));
    peer.closed().await;
}

#[test]
fn schema_and_canonical_output_are_strict() {
    for bad in [
        r#"{"exited":false,"out-data":""}"#,
        r#"{"exited":false,"exited":true}"#,
        r#"{"exited":true,"signal":1,"exitcode":0}"#,
        r#"{"exited":true,"exitcode":null}"#,
        r#"{"exited":true,"exitcode":1.0}"#,
        r#"{"exited":true,"signal":9223372036854775808}"#,
        r#"{"exited":true,"signal":9,"err-truncated":null}"#,
        r#"{"exited":true,"signal":9,"out-data":null}"#,
        r#"{"exited":true,"signal":9,"out-data":"YQ"}"#,
        r#"{"exited":true,"exitcode":0,"out-data":"YR=="}"#,
        r#"{"exited":false,"other":false}"#,
        r#"{"exited":false}{}"#,
    ] {
        assert!(
            matches!(protocol::status(bad.as_bytes()), Err(Error::Protocol)),
            "{bad}"
        );
    }
    let bytes = vec![42; MAX_OUTPUT_BYTES / 2];
    let data = |more: &[u8]| {
        serde_json::json!({"exited":true,"exitcode":-1,"out-data":STANDARD.encode(&bytes),"err-data":STANDARD.encode(more)}).to_string()
    };
    assert_eq!(
        protocol::status(data(&bytes).as_bytes()).unwrap().stderr,
        bytes
    );
    assert!(matches!(
        protocol::status(data(&vec![42; MAX_OUTPUT_BYTES / 2 + 1]).as_bytes()),
        Err(Error::Limit("decoded output"))
    ));
}

#[tokio::test]
async fn concurrent_starts_serialize_and_close_interrupts_only_the_stream() {
    let (c, mut p) = client().await;
    let c = Arc::new(c);
    let mut tasks = Vec::new();
    for _ in 0..16 {
        let client = c.clone();
        tasks.push(tokio::spawn(async move {
            client.start_command(&Context::default(), &sample()).await
        }));
    }
    for pid in 1..=16 {
        p.reply(None, &format!(r#""return":{{"pid":{pid}}}"#)).await;
    }
    for task in tasks {
        task.await.unwrap().unwrap();
    }
    let ctx = Context::default();
    let sample = sample();
    let (result, ()) = tokio::join!(c.start_command(&ctx, &sample), async {
        p.request(None).await;
        let (one, two) = tokio::join!(c.close(), c.close());
        one.unwrap();
        two.unwrap();
    });
    assert!(matches!(result, Err(Error::StartUncertain(e)) if matches!(*e, Error::Closed)));
    p.closed().await;
}

#[tokio::test]
async fn ambiguous_or_unmatched_start_acks_cannot_be_retried() {
    let ctx = Context::default();
    let sample = sample();
    for invalid in [
        r#""return":{"pid":0}"#,
        r#""return":{"pid":-1}"#,
        r#""return":{"pid":2,"pid":2}"#,
        r#""return":{"pid":9223372036854775808}"#,
        r#""return":{"pid":1.5}"#,
        r#""return":null"#,
        r#""return":{"pid":1},"id":3"#,
        r#""return":{"pid":1},"error":{"class":"X","desc":""}"#,
        r#""error":{"class":"X","desc":"a","desc":"b"}"#,
        r#""error":{"class":"X","desc":null}"#,
        r#""error":{"class":"","desc":"invalid"}"#,
    ] {
        let (c, mut p) = client().await;
        let (result, ()) = tokio::join!(c.start_command(&ctx, &sample), p.reply(None, invalid));
        assert!(matches!(result,Err(Error::StartUncertain(e)) if matches!(*e,Error::Protocol)));
        p.closed().await;
    }
    let (c, mut p) = client().await;
    let (result, ()) = tokio::join!(c.start_command(&ctx, &sample), async {
        // A well-formed reply with the wrong ID is not a correlated rejection.
        p.0.get_mut()
            .write_all(b"{\"id\":999,\"error\":{\"class\":\"X\",\"desc\":\"\"}}\n")
            .await
            .unwrap();
    });
    assert!(matches!(result, Err(Error::StartUncertain(_))));
}

#[tokio::test]
async fn invalid_options_and_cancelled_initialization_send_nothing() {
    let ready = Context::default();
    let cancelled = ready.child(Instant::now() + Duration::from_secs(1));
    cancelled.cancel();
    assert!(!ready.is_cancelled());
    for (ctx, timeout) in [
        (&ready, MAX_RPC_TIMEOUT + Duration::from_nanos(1)),
        (&cancelled, Duration::ZERO),
    ] {
        let (a, mut b) = duplex(512);
        let result = Client::new(
            ctx,
            a,
            Options {
                rpc_timeout: timeout,
            },
            |_| panic!("unexpected nonce"),
        )
        .await;
        assert!(matches!(result, Err(Error::Options | Error::Cancelled)));
        assert_eq!(b.read(&mut [0]).await.unwrap(), 0);
    }
    let (a, mut b) = duplex(512);
    assert!(matches!(
        Client::new(&ready, a, Options::default(), |_| Err(io::Error::other(
            "entropy"
        )))
        .await,
        Err(Error::Io(_))
    ));
    assert_eq!(b.read(&mut [0]).await.unwrap(), 0);
}

#[tokio::test]
async fn frame_bound_excludes_only_newline() {
    for length in [MAX_FRAME_BYTES, MAX_FRAME_BYTES + 1] {
        let (c, mut peer) = open(MAX_FRAME_BYTES + 2, b"").await;
        let mut response = br#"{"id":2,"return":{"pid":1}}"#.to_vec();
        response.resize(length, b' ');
        response.push(b'\n');
        peer.0.get_mut().write_all(&response).await.unwrap();
        let result = c.start_command(&Context::default(), &sample()).await;
        if length == MAX_FRAME_BYTES {
            assert!(result.is_ok());
        } else {
            assert!(
                matches!(result,Err(Error::StartUncertain(e)) if matches!(*e,Error::Limit("response frame")))
            );
        }
    }
}

#[tokio::test(start_paused = true)]
async fn a_slow_machine_is_not_a_lost_one() {
    let (c, mut p) = client().await;
    let c = c.patient();
    let handle = start(&c, &mut p, 7).await;
    let ctx = Context::default();
    let (status, ()) = tokio::join!(c.command_status(&ctx, &handle), async {
        tokio::time::sleep(PATIENCE - Duration::from_secs(1)).await;
        p.reply(Some(7), r#""return":{"exited":false}"#).await;
    });
    assert!(!status.unwrap().exited);
}
