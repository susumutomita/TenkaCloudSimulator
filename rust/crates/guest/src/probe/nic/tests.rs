use super::*;
use crate::{
    battle::instance::nic::descriptor,
    net::{
        packet::{parse_tcp_frame, test_frame},
        tcp::tests::{Guest, clock_now},
    },
    probe::{
        attachment::{Attachment, PersistentResource, new_session},
        observer::Observer,
        outcome::Outcome,
        owned::{Acceptance, Payload, SLOT_TEST},
    },
};
use std::{
    collections::BTreeSet,
    sync::{
        Mutex,
        atomic::{AtomicBool, AtomicUsize, Ordering::SeqCst},
    },
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::{
        UnixStream,
        unix::{OwnedReadHalf, OwnedWriteHalf},
    },
    sync::Mutex as Gate,
};

/// The host end of a cable, as the machine's owner holds it.
struct Cable {
    read: Gate<OwnedReadHalf>,
    write: OwnedWriteHalf,
    held: AtomicBool,
    closed: Context,
    refuse: AtomicBool,
    frames: AtomicUsize,
    permits: Arc<Mutex<BTreeSet<u16>>>,
}
impl Resource for Cable {
    #[expect(clippy::disallowed_methods, reason = "a database that is busy")]
    fn admit_exchange(&self, _: &Context, client: u16, port: u16) -> Result<Permit> {
        assert!(client >= 40000 && port == 80);
        // Nothing of the connection may leave before the answer.
        std::thread::sleep(Duration::from_millis(20));
        assert!(self.permits.lock().unwrap().insert(client));
        let permits = self.permits.clone();
        Ok(Box::new(move || {
            permits.lock().unwrap().remove(&client);
        }))
    }
    fn transact(
        &self,
        _: &Context,
        a: Acceptance<'_>,
        apply: &mut dyn FnMut() -> Outcome,
    ) -> Outcome {
        // As the card of a machine does: only an admitted connection passes.
        let admitted = match a.payload {
            Payload::Frame(d, frame) => parse_tcp_frame(frame).is_ok_and(|p| {
                let (client, ip) = match d {
                    TcpDirection::ToPeer => (p.source_port, p.source_ip),
                    TcpDirection::FromPeer => (p.destination_port, p.destination_ip),
                };
                ip != a.nic.local_ip || self.permits.lock().unwrap().contains(&client)
            }),
            Payload::Observation(_) => true,
        };
        if self.refuse.load(SeqCst) || !admitted {
            return Err(Failure::new(Error::OwnedSession));
        }
        self.frames.fetch_add(1, SeqCst);
        self.held.store(true, SeqCst);
        let outcome = apply();
        self.held.store(false, SeqCst);
        outcome
    }
    async fn read(&self, buf: &mut [u8]) -> Result<usize> {
        let mut stream = self.read.lock().await;
        tokio::select! {
            _ = self.closed.cancelled() => Err(Error::Closed),
            n = stream.read(buf) => n.map_err(|_| Error::Io),
        }
    }
    async fn writable(&self) -> Result<()> {
        self.write.writable().await.map_err(|_| Error::Io)
    }
    fn deliver(&self, packet: &[u8]) -> Result<bool> {
        assert!(self.held.load(SeqCst), "delivered without authority");
        match self.write.try_write(packet) {
            Ok(n) if n == packet.len() => Ok(true),
            Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => Ok(false),
            _ => Err(Error::Io),
        }
    }
    async fn close(&self) -> Result<()> {
        self.closed.cancel();
        Ok(())
    }
}
impl PersistentResource for Cable {
    fn persistent_descriptor(&self) -> Descriptor {
        plan()
    }
}
fn plan() -> Descriptor {
    let (d, _) = descriptor("0", "stack", "i-1", "10.0.1.0/24", "10.0.1.1", []).unwrap();
    d
}

/// The machine: its own TCP, a web server on port 80 and a metadata client.
/// It gives its end of the cable back, because a cut cable is a failure.
async fn machine(mut cable: UnixStream, call: bool) -> UnixStream {
    let d = plan();
    let mut guest = Guest::on(&d.config.nic);
    let mut web = guest.serve(80);
    let client = call.then(|| guest.call(50000));
    let mut held = Vec::new();
    let mut buf = vec![0; 1 << 16];
    let (mut asked, mut answer) = (false, Vec::new());
    loop {
        let mut out = guest.exchange(clock_now(), None);
        let mut rest = &held[..];
        while let Some(f) = frame::split(&mut rest).unwrap() {
            out.extend(guest.exchange(clock_now(), Some(f)));
        }
        let used = held.len() - rest.len();
        held.drain(..used);
        let s = guest.tcp(web);
        let mut request = [0; 512];
        if let Ok(n) = s.recv_slice(&mut request)
            && n > 0
        {
            assert!(request.starts_with(b"GET / HTTP/1.1\r\n"));
            s.send_slice(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
                .unwrap();
            s.close();
            web = guest.serve(80);
        }
        if let Some(id) = client {
            let s = guest.tcp(id);
            if !asked && s.may_send() {
                asked = s.send_slice(b"who am i").is_ok();
            }
            if let Ok(n) = s.recv_slice(&mut request) {
                answer.extend_from_slice(&request[..n]);
            }
        }
        out.extend(guest.exchange(clock_now(), None));
        for f in out {
            cable.write_all(&frame::pack(&f).unwrap()).await.unwrap();
        }
        if answer == b"i-1" {
            return cable;
        }
        if let Ok(read) = tokio::time::timeout(Duration::from_millis(5), cable.read(&mut buf)).await
        {
            match read {
                Ok(n) if n > 0 => held.extend_from_slice(&buf[..n]),
                _ => return cable,
            }
        }
    }
}

type Live = Attachment<Cable, Nic<Cable>>;
struct Bench {
    cable: Arc<Cable>,
    live: Live,
    card: Arc<Nic<Cable>>,
}
fn plug(stream: UnixStream) -> Bench {
    let (read, write) = stream.into_split();
    let cable = Arc::new(Cable {
        read: Gate::new(read),
        write,
        held: AtomicBool::new(false),
        closed: Context::default(),
        refuse: AtomicBool::new(false),
        frames: AtomicUsize::new(0),
        permits: Arc::default(),
    });
    let until = Instant::now() + Duration::from_secs(60);
    let owner = new_session(&Context::until(until), cable.clone()).unwrap();
    let mut card = None;
    let live = Attachment::attach(owner, &Context::default(), until, |owner, d, until| {
        let nic = Nic::start(
            owner,
            d,
            until,
            1,
            Box::new(|mut s: Stream<Cable>| {
                Box::pin(async move {
                    let mut question = [0; 8];
                    s.hop_limit()(1);
                    s.read_exact(&mut question).await.unwrap();
                    assert_eq!(&question, b"who am i");
                    s.write_all(b"i-1").await.unwrap();
                })
            }),
        )?;
        card = Some(nic.clone());
        Ok(nic)
    })
    .unwrap_or_else(|(_, e)| panic!("{e}"));
    Bench {
        cable,
        live,
        card: card.unwrap(),
    }
}
async fn get(stream: &mut (impl AsyncReadExt + AsyncWriteExt + Unpin)) -> String {
    stream
        .write_all(b"GET / HTTP/1.1\r\nHost: x\r\n\r\n")
        .await
        .unwrap();
    let mut text = String::new();
    stream.read_to_string(&mut text).await.unwrap();
    text
}

#[tokio::test]
async fn a_machine_serves_its_visitors_and_asks_for_metadata() {
    let _cards = SLOT_TEST.lock().await;
    let _observers = crate::probe::SLOT_TEST.lock().await;
    let (ours, theirs) = UnixStream::pair().unwrap();
    let guest = tokio::spawn(machine(theirs, false));
    let b = plug(ours);
    let ctx = Context::until(Instant::now() + Duration::from_secs(20));
    for _ in 0..3 {
        let mut stream = b.live.dial(&ctx, 80, None).await.unwrap();
        assert!(get(&mut stream).await.ends_with("\r\n\r\nok"));
    }
    // The same path that scores a service, with the evidence kept by the owner.
    let observer = Observer::new(b.card.clone(), 80, "/").unwrap();
    let seen = observer.observe(&ctx).await.unwrap();
    observer.wait(&ctx).await.unwrap();
    assert_eq!((seen.status, seen.route.peer_port), (200, 80));
    assert!(b.live.scope().is_some());
    assert!(b.cable.frames.load(SeqCst) > 20);

    b.live.close(&ctx).await.unwrap();
    while !b.cable.permits.lock().unwrap().is_empty() {
        assert!(!ctx.is_cancelled(), "every exchange ends");
        tokio::task::yield_now().await;
    }
    assert!(b.live.dial(&ctx, 80, None).await.is_err());
    guest.abort();

    let (ours, theirs) = UnixStream::pair().unwrap();
    let guest = tokio::spawn(machine(theirs, true));
    let b = plug(ours);
    let _plugged = guest.await.unwrap();
    b.live.close(&ctx).await.unwrap();
}

#[tokio::test]
async fn a_frame_without_authority_and_a_cut_cable_end_the_card() {
    let _guard = SLOT_TEST.lock().await;
    let ctx = Context::until(Instant::now() + Duration::from_secs(20));
    let d = plan();
    let n = &d.config.nic;
    let call = test_frame(
        (n.peer_mac, n.peer_ip, 50000),
        (n.local_mac, d.passive.local_ip, 80),
        b"",
    );
    for cut in [false, true] {
        let (ours, mut theirs) = UnixStream::pair().unwrap();
        let b = plug(ours);
        b.cable.refuse.store(!cut, SeqCst);
        // Noise for nobody costs no authority and does no harm.
        let mut noise = call.clone();
        noise[12] = 0x86;
        theirs
            .write_all(&frame::pack(&noise).unwrap())
            .await
            .unwrap();
        tokio::time::sleep(Duration::from_millis(50)).await;
        assert!(!b.card.lifetime.is_cancelled());
        if cut {
            drop(theirs);
        } else {
            theirs
                .write_all(&frame::pack(&call).unwrap())
                .await
                .unwrap();
        }
        b.card.lifetime.cancelled().await;
        let failure = b.live.wait(&ctx).await.unwrap_err();
        let expected = if cut {
            Error::Closed
        } else {
            Error::OwnedSession
        };
        assert_eq!(failure.causes(), [expected]);
        assert!(b.live.dial(&ctx, 80, None).await.is_err());
    }
}
