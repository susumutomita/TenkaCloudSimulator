use super::*;
use std::{
    pin::pin,
    sync::Arc,
    task::{Context, Poll, Waker},
};

/// What a future gives at once, if it waits for nothing.
fn now<T>(future: impl Future<Output = T>) -> Option<T> {
    match pin!(future).poll(&mut Context::from_waker(Waker::noop())) {
        Poll::Ready(value) => Some(value),
        Poll::Pending => None,
    }
}

fn message(qos: u8, size: usize) -> Message {
    Message {
        topic: "a".into(),
        payload: vec![0; size],
        qos,
        ..Message::default()
    }
}

#[test]
fn a_slow_reader_misses_messages_or_ends() {
    let client = Client::new("r", "p");
    for _ in 0..MAX_QUEUED + 1 {
        client.enqueue(message(0, 1));
    }
    assert_eq!(now(client.ending()), None);
    client.enqueue(message(1, 1));
    assert_eq!(now(client.ending()).map(|end| end.code), Some(1008));
    assert_eq!(now(client.next()), Some(None));

    let client = Client::new("r", "p");
    client.enqueue(message(1, MAX_QUEUED_BYTES));
    client.enqueue(message(1, 1));
    assert_eq!(now(client.ending()).map(|end| end.code), Some(1008));
}

#[test]
fn an_unacknowledged_message_holds_the_next_one_back() {
    let client = Client::new("r", "p");
    for id in 1..=MAX_IN_FLIGHT as u16 {
        client.enqueue(message(1, 1));
        assert_eq!(now(client.next()).flatten().map(|sent| sent.1), Some(id));
    }
    client.enqueue(message(1, 1));
    client.enqueue(message(0, 1));
    assert_eq!(now(client.next()), None);
    client.acknowledged(7);
    assert_eq!(now(client.next()).flatten().map(|sent| sent.1), Some(101));
    assert_eq!(now(client.next()).flatten().map(|sent| sent.1), Some(0));
}

#[test]
fn a_successor_waits_for_the_former_connection() {
    let broker = Arc::new(Broker::default());
    let first = broker.admit("r", "p").unwrap();
    assert!(first.join("id").is_none());
    let second = broker.admit("r", "p").unwrap();
    let former = second.join("id").unwrap();
    assert_eq!(now(former.ending()).map(|end| end.code), Some(1008));
    assert_eq!(now(former.served()), None);
    assert!(broker.subscribe(first.client(), "a", 1));
    assert!(broker.subscribe(second.client(), "+", 0));
    broker.deliver("r", &message(1, 1));
    assert_eq!(now(second.client().next()), Some(Some((message(0, 1), 0))));
    drop(first);
    assert_eq!(now(former.served()), Some(()));
    assert_eq!(now(second.client().next()), None);
}

#[test]
fn an_identity_cannot_take_every_place() {
    let broker = Arc::new(Broker::default());
    let seats: Vec<_> = (0..MAX_OPENING)
        .filter_map(|_| broker.admit("r", "p"))
        .collect();
    assert_eq!(seats.len(), MAX_OPENING);
    assert!(broker.admit("r", "p").is_none());
    assert!(broker.admit("r", "other").is_some());
    seats[0].join("id");
    assert!(broker.admit("r", "p").is_some());
    let mut closing = pin!(broker.close());
    let mut context = Context::from_waker(Waker::noop());
    assert!(closing.as_mut().poll(&mut context).is_pending());
    assert!(broker.admit("r", "other").is_none());
    drop(seats);
    assert!(closing.as_mut().poll(&mut context).is_ready());
}

#[test]
fn sizes_follow_the_table_of_the_specification() {
    assert_eq!(size(&[0x7f]), Ok(Some(127)));
    assert_eq!(size(&[0x80]), Ok(None));
    assert_eq!(size(&[0x80, 0x01]), Ok(Some(128)));
    assert_eq!(size(&[0xff, 0x7f]), Ok(Some(16_383)));
    assert_eq!(size(&[0xff, 0xff, 0x7f]), Err(End::LONG_PACKET));
    assert_eq!(size(&[0x80, 0x80, 0x80, 0x80]), Err(End::MALFORMED));
    for length in [0, 127, 128, 16_384] {
        let packet = packet::encode(3, 0, &vec![0; length]);
        let digits = packet.len() - 1 - length;
        assert_eq!(size(&packet[1..=digits]), Ok(Some(length)));
    }
}
