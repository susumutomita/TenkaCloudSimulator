use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering::SeqCst},
    time::Duration,
};
use tenka_sim_core::Task;
struct Clock(AtomicU8, AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        100
    }
    fn elapsed(&self) -> Duration {
        Duration::from_secs(self.1.load(SeqCst).into())
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, SeqCst));
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {}
}
#[test]
fn go_wire_frames_and_length_integrity() {
    let mut count = 0;
    for line in include_str!("frames.txt").lines() {
        let raw = (0..line.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&line[i..i + 2], 16).unwrap())
            .collect::<Vec<_>>();
        let m = Message::decode(&raw).unwrap();
        assert_eq!(m.encode().unwrap(), raw);
        for i in [0, 80, 119] {
            let mut damaged = raw.clone();
            damaged[i] ^= 1;
            assert!(Message::decode(&damaged).is_err());
        }
        assert!(Message::decode(&raw[..raw.len() - 1]).is_err());
        count += 1;
    }
    assert_eq!(count, 12);
}
#[test]
fn broken_handshake_duplicate_input_and_unconfirmed_output() {
    let host = Clock(1.into(), 0.into());
    let mut stream = Stream::default();
    let request = stream.connect(&host).unwrap().initial().to_vec();
    let mut c = stream.connect(&host).unwrap();
    assert_eq!(c.initial(), request);
    let send = |seq, kind, payload: &[u8]| {
        Message::new(&host, INPUT, seq, kind, payload)
            .unwrap()
            .encode()
            .unwrap()
    };
    let hello = send(0, 6, br#"{"ProcessedClientActions":[{"ActionStatus":1}]}"#);
    let action = c.receive(&host, &hello).unwrap();
    assert_eq!(action.frames.len(), 2);
    assert_eq!(Message::decode(&action.frames[0]).unwrap().kind, ACK);
    assert_eq!(Message::decode(&action.frames[1]).unwrap().payload_type, 7);
    assert!(
        c.receive(&host, &send(2, 1, b"later"))
            .unwrap()
            .input
            .is_none()
    );
    let resize = send(1, 3, br#"{"Rows":500,"Cols":0}"#);
    assert_eq!(
        c.receive(&host, &resize).unwrap().input,
        Some(Input::Size(300, 1))
    );
    assert!(c.handled().is_some());
    let duplicate = c.receive(&host, &resize).unwrap();
    assert_eq!(duplicate.frames.len(), 1);
    assert!(duplicate.input.is_none());
    let confirm = |n| {
        Message::new(
            &host,
            ACK,
            0,
            0,
            format!(r#"{{"AcknowledgedMessageSequenceNumber":{n}}}"#).as_bytes(),
        )
        .unwrap()
        .encode()
        .unwrap()
    };
    c.receive(&host, &confirm(1)).unwrap();
    let text = c.output(&host, b"sample").unwrap();
    assert_eq!(
        c.receive(&host, &send(2, 1, b"echo")).unwrap().input,
        Some(Input::Text(b"echo".to_vec()))
    );
    let mut c = stream.connect(&host).unwrap();
    assert_eq!(c.initial(), std::slice::from_ref(&text));
    let frames = c.begin_resume(&host).unwrap();
    assert_eq!(frames.len(), 2);
    assert_eq!(frames[0], text);
    c.receive(&host, &confirm(3)).unwrap();
    assert!(c.confirmed());
    assert_eq!(
        c.receive(&host, &send(2, 1, b"echo")).unwrap().input,
        Some(Input::Text(b"echo".to_vec()))
    );
    assert!(c.handled().is_some());
}
#[test]
fn reconnect_between_handshake_and_first_output() {
    let h = Clock(1.into(), 0.into());
    let packet = |kind, p: &[u8]| Message::new(&h, kind, 0, 6, p).unwrap().encode().unwrap();
    let mut stream = Stream::default();
    let mut c = stream.connect(&h).unwrap();
    let complete = c
        .receive(
            &h,
            &packet(
                INPUT,
                br#"{"ProcessedClientActions":[{"ActionStatus":0,"actionstatus":1}]}"#,
            ),
        )
        .unwrap()
        .frames
        .pop()
        .unwrap();
    let mut c = stream.connect(&h).unwrap();
    c.receive(
        &h,
        &packet(ACK, br#"{"AcknowledgedMessageSequenceNumber":1}"#),
    )
    .unwrap();
    assert!(!c.listening());
    assert!(c.begin_resume(&h).unwrap().is_empty());
    let first = c.output(&h, b"first").unwrap();
    assert_eq!(c.initial(), [complete, first.clone()]);
    let mut c = stream.connect(&h).unwrap();
    assert!(c.begin_resume(&h).is_err());
    c.receive(
        &h,
        &packet(ACK, br#"{"AcknowledgedMessageSequenceNumber":2}"#),
    )
    .unwrap();
    let replay = c.begin_resume(&h).unwrap();
    assert_eq!(replay[1], first);
    assert_eq!(Message::decode(&replay[2]).unwrap().sequence, 3);
    for ms in [200, 400, 800, 1600, 3200, 6400, 10000, 10000] {
        assert_eq!(c.delay(), Duration::from_millis(ms));
        assert_eq!(c.retry(&h).unwrap(), replay);
    }
    h.1.store(61, SeqCst);
    assert!(c.retry(&h).is_err());
    c.receive(
        &h,
        &packet(ACK, br#"{"AcknowledgedMessageSequenceNumber":3}"#),
    )
    .unwrap();
    assert!(c.confirmed());
    assert!(c.initial().is_empty());
    stream.pending = vec![vec![]; 100];
    stream.sent = 102;
    assert!(stream.connect(&h).is_err());
}
#[test]
fn ordered_scalars() {
    assert_eq!(
        payload::size(br#"{"Rows":1,"rows":2,"rows":null,"Cols":12}"#).unwrap(),
        Input::Size(2, 12)
    );
    assert!(payload::size(br#"{"Rows":-2,"rows":1}"#).is_err());
    assert!(
        payload::ack(
            br#"{"AcknowledgedMessageSequenceNumber":false,"AcknowledgedMessageSequenceNumber":2}"#
        )
        .is_err()
    );
}
#[test]
fn repeated_actions_reuse_struct_fields_until_reset() {
    assert_eq!(
        payload::ack(br#"{"AcknowledgedMessageSequenceNumber":-0}"#).unwrap(),
        0
    );
    assert!(
        payload::handshake(
            br#"{"ProcessedClientActions":[{"ActionStatus":1}],"processedClientActions":[{}]}"#
        )
        .is_ok()
    );
    for reset in ["null", "[]"] {
        let raw = format!(
            r#"{{"ProcessedClientActions":[{{"ActionStatus":1}}],"ProcessedClientActions":{reset},"processedClientActions":[{{}}]}}"#
        );
        assert!(payload::handshake(raw.as_bytes()).is_err());
    }
}
