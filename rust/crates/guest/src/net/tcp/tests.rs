use super::*;
static SERIAL: std::sync::Mutex<()> = std::sync::Mutex::new(());
const ZERO: Duration = Duration::ZERO;
fn route() -> TcpRoute {
    TcpRoute {
        local_ip: [192, 0, 2, 1].into(),
        peer_ip: [192, 0, 2, 2].into(),
        local_mac: [2, 0, 0, 0, 0, 1],
        peer_mac: [2, 0, 0, 0, 0, 2],
        local_port: 40000,
        peer_port: 80,
        any_peer_port: false,
    }
}
fn client() -> Engine {
    Engine::dial(route(), ZERO, 123).unwrap()
}

#[test]
fn fixed_destination_single_delivery_and_expiry() {
    let _guard = SERIAL.lock().unwrap();
    let mut client = client();
    let syn = client.poll(ZERO, None).unwrap().unwrap();
    let routes = TcpRoutes::new(&[route()]).unwrap();
    assert_eq!(routes.classify(TcpDirection::ToPeer, &syn), Ok(0));
    assert_eq!(client.poll(ZERO, None), Ok(None));
    assert_eq!(client.poll(ZERO, Some(&syn)), Err(Error::Frame));
    assert_eq!(client.poll(LIFETIME, None), Err(Error::Closed));
    assert_eq!(client.poll(ZERO, None), Err(Error::Closed));
    assert!(client.live.is_none());
}

#[test]
fn revocation_and_clock_rollback_are_terminal() {
    let _guard = SERIAL.lock().unwrap();
    let mut c = client();
    c.close();
    c.close();
    assert_eq!(c.poll(ZERO, None), Err(Error::Closed));
    let mut c = client();
    c.poll(Duration::from_millis(1), None).unwrap();
    assert_eq!(c.poll(ZERO, None), Err(Error::Closed));
    assert!(c.live.is_none());
}
#[test]
fn no_wildcard_and_no_unbounded_input() {
    let _guard = SERIAL.lock().unwrap();
    let wildcard = TcpRoute {
        peer_port: 0,
        any_peer_port: true,
        ..route()
    };
    assert!(matches!(
        Engine::dial(wildcard, ZERO, 0),
        Err(Error::Config)
    ));
    let mut c = client();
    for _ in 0..4096 {
        assert_eq!(c.poll(ZERO, Some(&[])), Err(Error::Frame));
    }
    assert_eq!(c.poll(ZERO, None), Err(Error::Budget));
    assert!(c.live.is_none());
}

#[test]
fn synthetic_peer_round_trip_without_host_io() {
    let _guard = SERIAL.lock().unwrap();
    let r = route();
    let mut client = client();
    let mut peer = Engine::new(
        TcpRoute {
            local_ip: r.peer_ip,
            local_mac: r.peer_mac,
            local_port: r.peer_port,
            peer_ip: r.local_ip,
            peer_mac: r.local_mac,
            peer_port: r.local_port,
            any_peer_port: false,
        },
        ZERO,
        456,
    )
    .unwrap();
    peer.at(ZERO)
        .unwrap()
        .socket()
        .listen((r.peer_ip, r.peer_port))
        .unwrap();
    let syn = client.poll(ZERO, None).unwrap().unwrap();
    let reply = peer.poll(ZERO, Some(&syn)).unwrap().unwrap();
    let mut foreign = reply.clone();
    foreign[6] ^= 2;
    assert_eq!(client.poll(ZERO, Some(&foreign)), Err(Error::Frame));
    assert_eq!(client.write(ZERO, b"x"), Err(Error::NotReady));
    let ack = client.poll(ZERO, Some(&reply)).unwrap().unwrap();
    peer.poll(ZERO, Some(&ack)).unwrap();
    assert_eq!(client.write(ZERO, b"ping"), Ok(4));
    let data = client.poll(ZERO, None).unwrap().unwrap();
    peer.poll(ZERO, Some(&data)).unwrap();
    peer.poll(ZERO, Some(&data)).unwrap();
    let mut buf = [0; 8];
    assert_eq!(peer.read(ZERO, &mut buf), Ok(4));
    assert_eq!(&buf[..4], b"ping");
    assert_eq!(peer.write(ZERO, b"pong"), Ok(4));
    let data = peer.poll(ZERO, None).unwrap().unwrap();
    client.poll(ZERO, Some(&data)).unwrap();
    assert_eq!(client.read(ZERO, &mut buf), Ok(4));
    assert_eq!(&buf[..4], b"pong");
    assert_eq!(client.write(LIFETIME, b"x"), Err(Error::Closed));
    assert_eq!(peer.read(LIFETIME, &mut buf), Err(Error::Closed));
}

#[test]
fn reservations_follow_close_drop_and_earliest_deadline() {
    let _guard = SERIAL.lock().unwrap();
    let mut engines: Vec<_> = (0..8).map(|_| client()).collect();
    assert!(matches!(
        Engine::dial(route(), ZERO, 0),
        Err(Error::Capacity)
    ));
    let first = &mut engines[0];
    let early = Duration::from_millis(25);
    first.limit_until(ZERO, early).unwrap();
    first.limit_until(ZERO, LIFETIME).unwrap();
    assert_eq!(first.poll(early, None), Err(Error::Closed));
    let mut replacement = client();
    first.close();
    assert!(matches!(
        Engine::dial(route(), ZERO, 0),
        Err(Error::Capacity)
    ));
    assert_eq!(replacement.limit_until(ZERO, ZERO), Err(Error::Closed));
    drop(engines);
    assert_eq!(ACTIVE.load(Ordering::Relaxed), 0);
}

#[test]
fn ingress_and_egress_share_the_same_byte_budget() {
    let _guard = SERIAL.lock().unwrap();
    let mut c = client();
    let syn = c.poll(ZERO, None).unwrap().unwrap();
    let mut remaining = (1 << 20) - syn.len();
    let full = [0; MAX_FRAME_BYTES];
    while remaining >= full.len() {
        assert_eq!(c.poll(ZERO, Some(&full)), Err(Error::Frame));
        remaining -= full.len();
    }
    assert_eq!(c.poll(ZERO, Some(&full[..remaining])), Err(Error::Frame));
    assert_eq!(c.poll(ZERO, Some(&[0])), Err(Error::Budget));
    assert_eq!(c.poll(ZERO, None), Err(Error::Closed));
}
