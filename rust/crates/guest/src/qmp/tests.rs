//! In-memory transport only. The peer observes requests before acknowledging them.
use super::*;
use std::sync::Arc;
use tokio::io::{BufReader, DuplexStream, duplex};

const UUID: &str = "12345678-1234-5678-9abc-123456789abc";
const GREETING: &str = r#"{"QMP":{"version":{"qemu":{"major":9,"minor":2,"micro":0},"package":""},"capabilities":[]}}"#;
const PAUSED: &str = r#"{"running":false,"status":"paused"}"#;
const RUNNING: &str = r#"{"running":true,"status":"running","singlestep":false}"#;

struct Peer(BufReader<DuplexStream>, u64);

impl Peer {
    async fn send(&mut self, reply: &str) {
        let line = format!("{reply}\r\n");
        self.0.get_mut().write_all(line.as_bytes()).await.unwrap();
    }

    async fn request(&mut self, command: &str) {
        self.1 += 1;
        let mut line = String::new();
        self.0.read_line(&mut line).await.unwrap();
        assert_eq!(
            line,
            format!("{{\"execute\":\"{command}\",\"id\":{}}}\n", self.1)
        );
    }

    async fn answer(&mut self, result: &str) {
        self.send(&format!(r#"{{"return":{result},"id":{}}}"#, self.1))
            .await;
    }

    async fn reply(&mut self, command: &str, result: &str) {
        self.request(command).await;
        self.answer(result).await;
    }

    async fn handshake(&mut self, uuid: &str) {
        self.send(GREETING).await;
        self.reply("qmp_capabilities", "{}").await;
        self.reply("query-uuid", &format!(r#"{{"UUID":"{uuid}"}}"#))
            .await;
    }

    async fn closed(&mut self) {
        assert_eq!(self.0.read(&mut [0]).await.unwrap(), 0);
    }
}

async fn open(uuid: &str) -> (Result<Client>, Peer) {
    let (a, b) = duplex(MAX_FRAME_BYTES + 100);
    let mut peer = Peer(BufReader::new(b), 0);
    let ctx = Context::default();
    let (client, ()) = tokio::join!(
        Client::new(&ctx, a, UUID, Options::default()),
        peer.handshake(uuid)
    );
    (client, peer)
}

async fn client() -> (Client, Peer) {
    let (result, peer) = open(&UUID.to_ascii_uppercase()).await;
    (result.unwrap(), peer)
}

#[tokio::test]
async fn ordered_activation_stop_and_quit() {
    let (client, mut peer) = client().await;
    let ctx = Context::default();
    tokio::join!(
        async {
            assert!(client.activate(&ctx).await.unwrap().running);
            assert!(matches!(client.activate(&ctx).await, Err(Error::NotPaused)));
            assert_eq!(client.stop(&ctx).await.unwrap().state, "paused");
            client.quit(&ctx).await.unwrap();
            assert!(matches!(
                client.query_status(&ctx).await,
                Err(Error::Closed)
            ));
        },
        async {
            peer.reply("query-status", r#"{"running":false,"status":"prelaunch"}"#)
                .await;
            peer.reply("cont", "{}").await;
            peer.reply("query-status", RUNNING).await;
            peer.reply("query-status", RUNNING).await;
            peer.request("stop").await;
            peer.send(
                r#"{"event":"STOP","timestamp":{"seconds":1,"microseconds":999999},"data":{}}"#,
            )
            .await;
            peer.answer("{}").await;
            peer.reply("query-status", PAUSED).await;
            peer.reply("quit", "{}").await;
            peer.closed().await;
        }
    );
}

#[tokio::test]
async fn identity_and_options_close_an_unusable_transport() {
    for uuid in [
        "",
        "00000000-0000-0000-0000-000000000000",
        "22345678-1234-5678-9abc-123456789abc",
    ] {
        let (result, mut peer) = open(uuid).await;
        assert!(matches!(result, Err(Error::Identity)));
        peer.closed().await;
    }
    for (uuid, rpc_timeout) in [
        ("bad", Duration::ZERO),
        (UUID, MAX_RPC_TIMEOUT + Duration::from_nanos(1)),
    ] {
        let (a, mut b) = duplex(8);
        assert!(matches!(
            Client::new(&Context::default(), a, uuid, Options { rpc_timeout }).await,
            Err(Error::Options)
        ));
        assert_eq!(b.read(&mut [0]).await.unwrap(), 0);
    }
}

#[tokio::test]
async fn correlated_rejection_is_recoverable_unverified_success_is_uncertain() {
    let (client, mut peer) = client().await;
    let ctx = Context::default();
    let rejection =
        |id| format!(r#"{{"error":{{"class":"GenericError","desc":"rejected"}},"id":{id}}}"#);
    tokio::join!(
        async {
            assert!(
                matches!(client.stop(&ctx).await, Err(Error::Remote {class, ..}) if class == "GenericError")
            );
            assert!(
                matches!(client.activate(&ctx).await, Err(Error::ControlUncertain{command:"cont",source}) if matches!(*source,Error::Remote{..}))
            );
            assert!(matches!(
                client.query_status(&ctx).await,
                Err(Error::Closed)
            ));
        },
        async {
            peer.request("stop").await;
            peer.send(&rejection(3)).await;
            peer.reply("query-status", PAUSED).await;
            peer.reply("cont", "{}").await;
            peer.request("query-status").await;
            peer.send(&rejection(6)).await;
        }
    );
    for status in [
        RUNNING,
        r#"{"running":false,"status":"shutdown"}"#,
        r#"{"running":true,"status":"paused"}"#,
    ] {
        let (client, mut peer) = self::client().await;
        let (result, ()) = tokio::join!(client.stop(&ctx), async {
            peer.reply("stop", "{}").await;
            peer.reply("query-status", status).await;
        });
        assert!(matches!(
            result,
            Err(Error::ControlUncertain {
                command: "stop",
                ..
            })
        ));
        peer.closed().await;
    }
}

#[tokio::test]
async fn quit_requires_a_correlated_empty_acknowledgement() {
    for reply in [
        "",
        r#"{"id":999,"return":{}}"#,
        r#"{"id":3,"return":{"extra":true}}"#,
        r#"{"id":3,"return":{},"id":3}"#,
        r#"{"id":3,"error":{"class":"X","desc":"bad"},"return":{}}"#,
        r#"{"id":3,"return":null}"#,
        r#"{"id":3,"error":{"class":"","desc":""}}"#,
        r#"{"id":3,"return":{},"unknown":true}"#,
        r#"{"id":3.0,"return":{}}"#,
    ] {
        let (client, mut peer) = client().await;
        let ctx = Context::default();
        let (result, ()) = tokio::join!(client.quit(&ctx), async move {
            peer.request("quit").await;
            if !reply.is_empty() {
                peer.send(reply).await;
            }
        });
        assert!(matches!(
            result,
            Err(Error::ControlUncertain {
                command: "quit",
                ..
            })
        ));
        assert!(matches!(client.quit(&ctx).await, Err(Error::Closed)));
    }
}

#[tokio::test]
async fn bounded_frames_and_shared_event_budget() {
    for count in [MAX_EVENTS, MAX_EVENTS + 1] {
        let (client, mut peer) = client().await;
        let ctx = Context::default();
        let (result, ()) = tokio::join!(client.stop(&ctx), async {
            peer.request("stop").await;
            for _ in 0..count - 1 {
                peer.send(r#"{"event":"STOP"}"#).await;
            }
            peer.answer("{}").await;
            peer.request("query-status").await;
            peer.send(r#"{"event":"STOP"}"#).await;
            peer.answer(PAUSED).await;
        });
        if count == MAX_EVENTS {
            assert_eq!(result.unwrap().state, "paused");
        } else {
            assert!(
                matches!(result,Err(Error::ControlUncertain{source,..}) if matches!(*source, Error::Limit))
            );
        }
    }
    let (client, mut peer) = client().await;
    peer.0
        .get_mut()
        .write_all(&vec![b'x'; MAX_FRAME_BYTES + 2])
        .await
        .unwrap();
    assert!(matches!(
        client.query_status(&Context::default()).await,
        Err(Error::Limit)
    ));
}

#[tokio::test]
async fn concurrent_callers_queue_and_cancellation_is_scoped() {
    let (client, mut peer) = client().await;
    let client = Arc::new(client);
    let ctx = Context::default();
    let mut tasks = Vec::new();
    for _ in 0..10 {
        let c = client.clone();
        let op = ctx.clone();
        tasks.push(tokio::spawn(async move { c.query_status(&op).await }));
    }
    for _ in 0..10 {
        peer.reply("query-status", RUNNING).await;
    }
    for task in tasks {
        assert!(task.await.unwrap().unwrap().running);
    }
    let (outcome, ()) = tokio::join!(client.quit(&ctx), async {
        peer.request("quit").await;
        let queued = Context::until(Instant::now() + Duration::from_millis(5));
        assert!(matches!(client.stop(&queued).await, Err(Error::Deadline)));
        ctx.cancel();
    });
    assert!(
        matches!(outcome,Err(Error::ControlUncertain{command:"quit",source}) if matches!(*source, Error::Cancelled))
    );
    peer.closed().await;
}

#[tokio::test]
async fn deadline_close_and_future_drop_interrupt_pending_io() {
    let ctx = Context::default();
    let (c, mut peer) = client().await;
    let deadline = Context::until(Instant::now() + Duration::from_millis(20));
    let (result, ()) = tokio::join!(c.query_status(&deadline), peer.request("query-status"));
    assert!(matches!(result, Err(Error::Deadline)));
    peer.closed().await;

    let (c, mut peer) = client().await;
    let (result, ()) = tokio::join!(c.stop(&ctx), async {
        peer.request("stop").await;
        c.close().await.unwrap();
        c.close().await.unwrap();
    });
    assert!(matches!(
        result,
        Err(Error::ControlUncertain {
            command: "stop",
            ..
        })
    ));
    peer.closed().await;

    let (c, mut peer) = client().await;
    tokio::select! {
        _ = c.quit(&ctx) => panic!("quit returned without acknowledgement"),
        _ = peer.request("quit") => {}
    }
    peer.closed().await;
    assert!(matches!(c.query_status(&ctx).await, Err(Error::Closed)));
}

#[tokio::test]
async fn a_partial_write_is_uncertain_but_a_cancelled_caller_never_sends() {
    let (a, b) = duplex(1);
    let mut peer = Peer(BufReader::new(b), 0);
    let ctx = Context::default();
    let (client, ()) = tokio::join!(
        Client::new(&ctx, a, UUID, Options::default()),
        peer.handshake(UUID)
    );
    let client = client.unwrap();
    let cancelled = Context::default();
    cancelled.cancel();
    assert!(matches!(
        client.stop(&cancelled).await,
        Err(Error::Cancelled)
    ));
    let (result, ()) = tokio::join!(client.quit(&ctx), async {
        assert_eq!(peer.0.read_u8().await.unwrap(), b'{');
        ctx.cancel();
    });
    assert!(
        matches!(result,Err(Error::ControlUncertain{command:"quit",source}) if matches!(*source, Error::Cancelled))
    );
    peer.closed().await;
}

#[test]
fn malformed_frames_never_count_as_events_or_status() {
    for bad in [
        r#"{"event":"STOP","data":{"a":0,"\u0061":0}}"#,
        r#"{"event":"STOP","data":[{"a":1,"a":2}]}"#,
        r#"{"event":"STOP"} {}"#,
        r#"{"event":"STOP","event":"STOP"}"#,
    ] {
        assert!(matches!(
            protocol::validate(&mut bad.as_bytes().to_vec()),
            Err(Error::Protocol)
        ));
    }
    assert!(matches!(
        protocol::validate(&mut [0xff]),
        Err(Error::Protocol)
    ));
    let mut nested = format!("{}{}", "[".repeat(34), "]".repeat(34)).into_bytes();
    assert!(matches!(protocol::validate(&mut nested), Err(Error::Limit)));
    let mut valid = br#"{"event":"\ud800","data":{"large":1e900}}"#.to_vec();
    protocol::validate(&mut valid).unwrap();
    assert!(protocol::response(&valid, 3).unwrap().is_none());
    for bad in [
        r#"{"event":""}"#,
        r#"{"event":"STOP","id":3}"#,
        r#"{"event":"STOP","data":null}"#,
        r#"{"event":"STOP","timestamp":{"seconds":-1,"microseconds":0}}"#,
        r#"{"event":"STOP","timestamp":{"seconds":1,"microseconds":1000000}}"#,
        r#"{"event":"STOP","timestamp":{"seconds":1.0,"microseconds":0}}"#,
    ] {
        assert!(protocol::response(bad.as_bytes(), 3).is_err());
    }
    for bad in [
        r#"{"running":true,"status":"paused"}"#,
        r#"{"running":false,"status":"unknown"}"#,
        r#"{"running":null,"status":"paused"}"#,
        r#"{"running":false,"status":"paused","singlestep":null}"#,
    ] {
        assert!(protocol::status(bad.as_bytes()).is_err());
    }
    for bad in [
        GREETING.replace("9", "-1"),
        GREETING.replace("[]", "null"),
        GREETING.replace("\"\"", "null"),
        GREETING.replace("minor", "minor2"),
    ] {
        assert!(protocol::greeting(bad.as_bytes()).is_err());
    }
}
