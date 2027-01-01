use super::*;
use crate::net::arp;

const ZERO: Duration = Duration::ZERO;
const LOCAL: [u8; 6] = [2, 0, 0, 0, 0, 1];
const PEER: [u8; 6] = [2, 0, 0, 0, 0, 2];

fn nic() -> ProbeNic {
    ProbeNic {
        local_ip: [198, 51, 100, 2].into(),
        peer_ip: [10, 0, 1, 4].into(),
        local_mac: LOCAL,
        peer_mac: PEER,
        service_ports: vec![80, 8080],
    }
}
fn passive() -> TcpRoute {
    TcpRoute {
        local_ip: [169, 254, 169, 254].into(),
        local_port: 80,
        peer_port: 0,
        any_peer_port: true,
        ..route(1, 1)
    }
}
fn route(local_port: u16, peer_port: u16) -> TcpRoute {
    let n = nic();
    TcpRoute {
        local_ip: n.local_ip,
        peer_ip: n.peer_ip,
        local_mac: n.local_mac,
        peer_mac: n.peer_mac,
        local_port,
        peer_port,
        any_peer_port: false,
    }
}
fn waker() -> &'static Waker {
    Waker::noop()
}

pub(crate) fn clock_now() -> Duration {
    static START: std::sync::LazyLock<tokio::time::Instant> =
        std::sync::LazyLock::new(tokio::time::Instant::now);
    START.elapsed()
}

/// The TCP of the machine at the other end of the cable.
pub(crate) struct Guest {
    nic: ProbeNic,
    iface: Interface,
    sockets: SocketSet<'static>,
}
impl Guest {
    fn new() -> Self {
        Self::on(&nic())
    }
    pub(crate) fn on(nic: &ProbeNic) -> Self {
        let mut config = Config::new(HardwareAddress::Ip);
        config.random_seed = 7;
        let mut iface = Interface::new(config, &mut link::Link::default(), Instant::ZERO);
        iface.update_ip_addrs(|ips| {
            ips.push(IpCidr::new(nic.peer_ip.into(), 32)).unwrap();
        });
        Self {
            nic: nic.clone(),
            iface,
            sockets: SocketSet::new(vec![]),
        }
    }
    pub(crate) fn serve(&mut self, port: u16) -> SocketHandle {
        let mut s = connection::socket();
        s.listen(port).unwrap();
        self.sockets.add(s)
    }
    pub(crate) fn call(&mut self, from: u16) -> SocketHandle {
        let mut s = connection::socket();
        let to = passive();
        s.connect(self.iface.context(), (to.local_ip, to.local_port), from)
            .unwrap();
        self.sockets.add(s)
    }
    pub(crate) fn tcp(&mut self, id: SocketHandle) -> &mut tcp::Socket<'static> {
        self.sockets.get_mut(id)
    }
    pub(crate) fn exchange(&mut self, now: Duration, input: Option<&[u8]>) -> Vec<Vec<u8>> {
        let mut out = Vec::new();
        let mut link = link::Link {
            input: input.map(|f| &f[14..]),
            output: None,
        };
        self.iface
            .poll_ingress_single(clock(now), &mut link, &mut self.sockets);
        loop {
            if link.output.is_none() {
                self.iface
                    .poll_egress(clock(now), &mut link, &mut self.sockets);
            }
            let Some(mut frame) = link.output.take() else {
                return out;
            };
            frame[..6].copy_from_slice(&self.nic.local_mac);
            frame[6..12].copy_from_slice(&self.nic.peer_mac);
            frame[12..14].copy_from_slice(&[8, 0]);
            out.push(frame);
        }
    }
}
fn stack() -> Stack {
    let n = nic();
    let arp = arp::Responder::new(arp::Config {
        guest_ip: n.peer_ip.into(),
        gateway_ip: "10.0.1.1".parse().unwrap(),
        guest_mac: n.peer_mac,
        gateway_mac: n.local_mac,
    })
    .unwrap();
    Stack::new(n, passive(), Some(arp), ZERO, 123).unwrap()
}
/// Carry every frame in both directions until both ends are quiet.
fn settle(a: &mut Stack, b: &mut Guest, now: Duration) -> usize {
    let mut frames = 0;
    let mut input = b.exchange(now, None);
    loop {
        for f in std::mem::take(&mut input) {
            frames += 1;
            a.receive(now, &f);
        }
        while let Some(f) = a.poll(now) {
            frames += 1;
            input.extend(b.exchange(now, Some(&f)));
        }
        if input.is_empty() {
            return frames;
        }
    }
}
fn read(a: &mut Stack, id: Id) -> Poll<Result<Vec<u8>, Error>> {
    let mut buf = vec![0; 4096];
    a.read(id, &mut buf, waker()).map_ok(|n| buf[..n].to_vec())
}

#[test]
fn a_service_of_the_guest_answers_and_the_port_comes_back() {
    let (mut a, mut b) = (stack(), Guest::new());
    let web = b.serve(80);
    let id = a.dial(route(40000, 80), Duration::from_secs(10)).unwrap();
    assert!(a.connected(id, waker()).is_pending());
    settle(&mut a, &mut b, ZERO);
    assert_eq!(a.connected(id, waker()), Poll::Ready(Ok(())));
    assert_eq!(a.write(id, b"ping", waker()), Poll::Ready(Ok(4)));
    settle(&mut a, &mut b, ZERO);
    let mut buf = [0; 8];
    assert_eq!(b.tcp(web).recv_slice(&mut buf), Ok(4));
    b.tcp(web).send_slice(b"pong").unwrap();
    b.tcp(web).close();
    assert!(read(&mut a, id).is_pending());
    settle(&mut a, &mut b, ZERO);
    assert_eq!(read(&mut a, id), Poll::Ready(Ok(b"pong".to_vec())));
    assert_eq!(read(&mut a, id), Poll::Ready(Ok(vec![])));
    assert!(a.gone(id, waker()).is_pending());
    a.release(id);
    settle(&mut a, &mut b, ZERO);
    assert_eq!(a.poll(Duration::from_secs(1)), None);
    assert!(a.gone(id, waker()).is_ready());
    assert_eq!(a.poll_at(Duration::from_secs(1)), None);

    // Who still holds the old connection does not touch the next one.
    let (old, now) = (id, Duration::from_secs(20));
    settle(&mut a, &mut b, now);
    b.serve(80);
    let id = a.dial(route(40000, 80), now * 2).unwrap();
    settle(&mut a, &mut b, now);
    assert_eq!(read(&mut a, old), Poll::Ready(Err(Error::Closed)));
    let sent = a.write(old, b"x", waker());
    assert_eq!(sent, Poll::Ready(Err(Error::Closed)));
    a.finish(old);
    a.release(old);
    assert!(a.gone(old, waker()).is_ready());
    assert_eq!(a.write(id, b"ping", waker()), Poll::Ready(Ok(4)));
    assert_eq!(a.dialed(), 1);
}

#[test]
fn a_refused_an_expired_and_an_exhausted_exchange_say_why_they_ended() {
    let (mut a, mut b) = (stack(), Guest::new());
    let end = Duration::from_secs(10);
    let refused = a.dial(route(40000, 8080), end).unwrap();
    settle(&mut a, &mut b, ZERO);
    assert_eq!(
        a.connected(refused, waker()),
        Poll::Ready(Err(Error::Refused))
    );

    let web = b.serve(80);
    let old = a.dial(route(40001, 80), end).unwrap();
    settle(&mut a, &mut b, ZERO);
    assert_eq!(a.poll_at(ZERO), Some(end));
    settle(&mut a, &mut b, end);
    assert_eq!(read(&mut a, old), Poll::Ready(Err(Error::Expired)));
    assert_eq!(b.tcp(web).state(), tcp::State::Closed, "the guest is told");

    let web = b.serve(80);
    let big = a.dial(route(40002, 80), end * 2).unwrap();
    let mut got = 0;
    let error = loop {
        settle(&mut a, &mut b, end);
        if b.tcp(web).can_send() {
            b.tcp(web).send_slice(&[7; 8192]).unwrap();
        }
        match read(&mut a, big) {
            Poll::Ready(Ok(data)) => got += data.len(),
            Poll::Ready(Err(e)) => break e,
            Poll::Pending => {}
        }
    };
    assert_eq!(error, Error::Budget);
    assert!((900_000..1 << 20).contains(&got), "{got}");
}

#[test]
fn the_guest_reaches_the_passive_service_with_a_hop_limit() {
    let (mut a, mut b) = (stack(), Guest::new());
    assert!(a.accept(waker()).is_pending());
    let call = b.call(50000);
    settle(&mut a, &mut b, ZERO);
    let Poll::Ready(Some(id)) = a.accept(waker()) else {
        panic!("no connection");
    };
    assert_eq!(id.port, Port::Accepted(50000));
    assert!(a.accept(waker()).is_pending());
    b.tcp(call).send_slice(b"GET").unwrap();
    settle(&mut a, &mut b, ZERO);
    assert_eq!(read(&mut a, id), Poll::Ready(Ok(b"GET".to_vec())));
    a.set_hop_limit(id, 1);
    assert_eq!(a.write(id, b"200", waker()), Poll::Ready(Ok(3)));
    let answer = a.poll(ZERO).unwrap();
    assert_eq!(answer[22], 1, "time to live");
    b.exchange(ZERO, Some(&answer));
    let mut buf = [0; 8];
    assert_eq!(b.tcp(call).recv_slice(&mut buf), Ok(3));
    a.release(id);
    settle(&mut a, &mut b, ZERO);
    b.tcp(call).close();
    settle(&mut a, &mut b, ZERO);
    // The closed connection keeps its port for a second, not for ever.
    assert!(a.connections.contains_key(&id.port));
    settle(&mut a, &mut b, Duration::from_secs(1));
    assert!(a.connections.is_empty());
}

#[test]
fn connections_beyond_the_limit_wait_until_one_is_released() {
    let (mut a, mut b) = (stack(), Guest::new());
    let calls: Vec<_> = (0..9).map(|i| b.call(50000 + i)).collect();
    settle(&mut a, &mut b, ZERO);
    let mut ids = Vec::new();
    while let Poll::Ready(Some(id)) = a.accept(waker()) {
        ids.push(id);
    }
    assert_eq!(ids.len(), MAX_ACCEPTED);
    a.release(ids[0]);
    // The ninth SYN was lost. TCP sends it again after a second.
    let later = Duration::from_millis(1100);
    settle(&mut a, &mut b, later);
    assert!(a.accept(waker()).is_ready());
    assert!(calls.iter().all(|&c| b.tcp(c).is_active()));
}

#[test]
fn frames_for_nobody_are_dropped() {
    let (mut a, mut b) = (stack(), Guest::new());
    let call = b.call(50000);
    let syn = b.exchange(ZERO, None).remove(0);
    for edit in [
        (0, 9u8),   // another destination MAC
        (6, 9),     // another source MAC
        (12, 0x86), // not IPv4
        (30, 8),    // another destination, which also breaks the checksum
        (37, 81),   // another port
    ] {
        let mut f = syn.clone();
        f[edit.0] = edit.1;
        assert!(!a.claims(&f), "{edit:?}");
        a.receive(ZERO, &f);
    }
    assert!(!a.claims(&[]) && a.connections.is_empty());
    assert!(a.claims(&syn));
    settle(&mut a, &mut b, Duration::from_millis(1100));
    assert!(b.tcp(call).may_send());
    a.shutdown();
    assert_eq!(a.accept(waker()), Poll::Ready(None));
    assert_eq!(
        a.poll(Duration::from_secs(2)).map(|f| f[47] & RST),
        Some(RST)
    );
}

#[test]
fn a_flood_is_cut_to_the_budget_of_a_minute() {
    let mut a = stack();
    let mut ask = vec![0u8; 42];
    ask[..6].fill(255);
    ask[6..12].copy_from_slice(&PEER);
    ask[12..22].copy_from_slice(&[8, 6, 0, 1, 8, 0, 6, 4, 0, 1]);
    ask[22..28].copy_from_slice(&PEER);
    ask[28..32].copy_from_slice(&[10, 0, 1, 4]);
    ask[38..42].copy_from_slice(&[10, 0, 1, 1]);
    let mut answers = 0;
    for _ in 0..NIC.0 {
        a.receive(ZERO, &ask);
        answers += usize::from(a.poll(ZERO).is_some());
    }
    assert_eq!(answers, NIC.0 / 2);
    a.receive(WINDOW, &ask);
    assert!(a.poll(WINDOW).is_some());
}

#[test]
fn only_routes_of_this_nic_can_be_dialed() {
    let mut a = stack();
    let end = Duration::from_secs(10);
    for bad in [
        route(40000, 22),
        TcpRoute {
            peer_ip: [10, 0, 1, 5].into(),
            ..route(40000, 80)
        },
        passive(),
    ] {
        assert_eq!(a.dial(bad, end), Err(Error::Config));
    }
    a.dial(route(40000, 80), end).unwrap();
    assert_eq!(a.dial(route(40000, 80), end), Err(Error::Config));
    assert_eq!(a.dialed(), 1);
    let narrow = TcpRoute {
        any_peer_port: false,
        peer_port: 9,
        ..passive()
    };
    assert!(Stack::new(nic(), narrow, None, ZERO, 0).is_err());
}
