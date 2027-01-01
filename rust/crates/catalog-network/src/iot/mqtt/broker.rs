//! The connections of this process and the messages that wait for them. A
//! publisher only appends to their queues, so a slow subscriber delays nobody.
use super::{MAX_CONNECTIONS, MAX_IN_FLIGHT, MAX_OPENING, MAX_QUEUED, MAX_QUEUED_BYTES};
use super::{MAX_SUBSCRIPTIONS, Message};
use crate::iot::message::matches;
use std::{
    borrow::Cow,
    collections::{BTreeMap, BTreeSet, VecDeque},
    sync::{Arc, Mutex, MutexGuard, PoisonError},
};
use tokio::sync::Notify;

/// Why a connection ends: a WebSocket status and its reason.
#[derive(Clone, Debug, PartialEq)]
pub struct End {
    pub code: u16,
    pub reason: Cow<'static, str>,
    /// Nobody gets the Will of a client that left, or that the simulator left.
    pub quiet: bool,
}

impl End {
    pub const DISCONNECTED: Self = Self::quietly(1000, "Disconnected.");
    pub const STOPPING: Self = Self::quietly(1001, "The simulator is stopping.");
    pub const LIFETIME: Self = Self::new(1001, "A WebSocket connection lasts at most 24 hours.");
    pub const MALFORMED: Self = Self::new(1002, "The packet is not valid MQTT 3.1.1.");
    pub const FRAME: Self = Self::new(1002, "The WebSocket frame is not valid.");
    pub const KIND: Self = Self::new(1003, "MQTT packets are sent in binary WebSocket messages.");
    pub const LATE: Self = Self::new(1008, "The client did not send or read a packet in time.");
    pub const CREDENTIALS: Self = Self::new(
        1008,
        "The credentials of the connection are no longer valid.",
    );
    pub const CLOSED: Self = Self::new(1000, "The client closed the connection.");
    pub const LONG_FRAME: Self = Self::new(1009, "A WebSocket frame holds at most 256 KB.");
    pub const LONG_PACKET: Self = Self::new(1009, "A message payload holds at most 128 KB.");
    pub const STATE: Self = Self::new(1011, "Simulator state operation failed.");
    pub(super) const SECOND: Self = Self::refused("QoS 2 is not supported.");

    const fn new(code: u16, reason: &'static str) -> Self {
        Self {
            code,
            reason: Cow::Borrowed(reason),
            quiet: false,
        }
    }

    const fn quietly(code: u16, reason: &'static str) -> Self {
        Self {
            code,
            reason: Cow::Borrowed(reason),
            quiet: true,
        }
    }

    pub(super) const fn refused(reason: &'static str) -> Self {
        Self::new(1008, reason)
    }
}

/// One connection, as the publishers and the two tasks that serve it see it.
pub struct Client {
    pub region: String,
    pub principal: String,
    out: Mutex<Outgoing>,
    changed: Notify,
}

#[derive(Default)]
struct Outgoing {
    ended: Option<End>,
    queue: VecDeque<Message>,
    /// The bytes of the payloads in the queue.
    size: usize,
    unacked: BTreeSet<u16>,
    /// The last packet identifier that was used.
    packet: u16,
    /// Its Will, if any, was published.
    served: bool,
}

impl Client {
    pub(super) fn new(region: &str, principal: &str) -> Self {
        Self {
            region: region.into(),
            principal: principal.into(),
            out: Mutex::default(),
            changed: Notify::new(),
        }
    }

    fn change<T>(&self, change: impl FnOnce(&mut Outgoing) -> T) -> T {
        let result = change(&mut lock(&self.out));
        self.changed.notify_waiters();
        result
    }

    /// Wait until something is found in the state of the connection.
    async fn when<T>(&self, mut find: impl FnMut(&mut Outgoing) -> Option<T>) -> T {
        loop {
            // It is created first, so that no change after the look is missed.
            let changed = self.changed.notified();
            if let Some(found) = find(&mut lock(&self.out)) {
                return found;
            }
            changed.await;
        }
    }

    /// End the connection. The first reason stays.
    pub fn end(&self, end: End) {
        self.change(|out| out.end(end));
    }

    /// Wait until the connection is to end.
    pub async fn ending(&self) -> End {
        self.when(|out| out.ended.clone()).await
    }

    /// Wait until nothing more is published for the connection.
    pub async fn served(&self) {
        self.when(|out| out.served.then_some(())).await;
    }

    /// Wait for a message that may be sent now. One of QoS 1 comes with its
    /// packet identifier. Nothing comes after the end of the connection.
    pub async fn next(&self) -> Option<(Message, u16)> {
        self.when(|out| match out.ended {
            Some(_) => Some(None),
            None => out.next().map(Some),
        })
        .await
    }

    pub fn acknowledged(&self, packet: u16) {
        self.change(|out| out.unacked.remove(&packet));
    }

    pub(super) fn enqueue(&self, message: Message) {
        self.change(|out| out.enqueue(message));
    }
}

impl Outgoing {
    fn end(&mut self, end: End) {
        if self.ended.is_none() {
            self.ended = Some(end);
            self.queue.clear();
        }
    }

    fn enqueue(&mut self, message: Message) {
        let size = self.size + message.payload.len();
        if self.ended.is_some() {
        } else if self.queue.len() < MAX_QUEUED && size <= MAX_QUEUED_BYTES {
            self.size = size;
            self.queue.push_back(message);
        } else if message.qos > 0 {
            self.end(End::refused("The client reads its messages too slowly."));
        }
    }

    fn next(&mut self) -> Option<(Message, u16)> {
        let full = self.unacked.len() >= MAX_IN_FLIGHT;
        let message = self.queue.pop_front_if(|first| first.qos == 0 || !full)?;
        self.size -= message.payload.len();
        if message.qos == 0 {
            return Some((message, 0));
        }
        loop {
            self.packet = self.packet.wrapping_add(1);
            if self.packet != 0 && self.unacked.insert(self.packet) {
                return Some((message, self.packet));
            }
        }
    }
}

/// The MQTT connections of the process.
#[derive(Default)]
pub struct Broker {
    state: Mutex<Connections>,
    left: Notify,
}

#[derive(Default)]
struct Connections {
    open: Vec<Connection>,
    stopped: bool,
}

struct Connection {
    client: Arc<Client>,
    connected: bool,
    /// The client identifier while the connection has it.
    id: Option<String>,
    filters: BTreeMap<String, u8>,
}

impl Connections {
    fn find(&mut self, client: &Arc<Client>) -> Option<&mut Connection> {
        self.open
            .iter_mut()
            .find(|open| Arc::ptr_eq(&open.client, client))
    }
}

impl Broker {
    /// The place of a new connection, or none when too many are open.
    pub(super) fn admit(self: &Arc<Self>, region: &str, principal: &str) -> Option<Seat> {
        let mut state = lock(&self.state);
        // An identity that may not connect cannot keep the others out.
        let opening = state
            .open
            .iter()
            .filter(|open| !open.connected && open.client.principal == principal)
            .count();
        if state.stopped || state.open.len() >= MAX_CONNECTIONS || opening >= MAX_OPENING {
            return None;
        }
        let client = Arc::new(Client::new(region, principal));
        state.open.push(Connection {
            client: client.clone(),
            connected: false,
            id: None,
            filters: BTreeMap::new(),
        });
        Some(Seat {
            broker: self.clone(),
            client,
        })
    }

    pub(super) fn subscribe(&self, client: &Arc<Client>, filter: &str, qos: u8) -> bool {
        let mut state = lock(&self.state);
        let Some(connection) = state.find(client) else {
            return false;
        };
        let filters = &mut connection.filters;
        if !filters.contains_key(filter) && filters.len() >= MAX_SUBSCRIPTIONS {
            return false;
        }
        filters.insert(filter.into(), qos);
        true
    }

    pub(super) fn unsubscribe(&self, client: &Arc<Client>, filter: &str) {
        if let Some(connection) = lock(&self.state).find(client) {
            connection.filters.remove(filter);
        }
    }

    /// Queue a message once for every client with a matching filter, with the
    /// highest QoS that those filters were granted.
    pub fn deliver(&self, region: &str, message: &Message) {
        for open in &lock(&self.state).open {
            if open.id.is_none() || open.client.region != region {
                continue;
            }
            let granted = open
                .filters
                .iter()
                .filter(|(filter, _)| matches(filter, &message.topic))
                .map(|(_, qos)| *qos)
                .max();
            if let Some(granted) = granted {
                open.client.enqueue(Message {
                    topic: message.topic.clone(),
                    payload: message.payload.clone(),
                    qos: message.qos.min(granted),
                    ..Message::default()
                });
            }
        }
    }

    /// End every connection and admit no other. None of them uses the database
    /// when it returns.
    pub async fn close(&self) {
        {
            let mut state = lock(&self.state);
            state.stopped = true;
            for open in &state.open {
                open.client.end(End::STOPPING);
            }
        }
        loop {
            let left = self.left.notified();
            if lock(&self.state).open.is_empty() {
                return;
            }
            left.await;
        }
    }
}

/// The place that a connection takes until it is dropped.
pub struct Seat {
    broker: Arc<Broker>,
    client: Arc<Client>,
}

impl Seat {
    pub fn client(&self) -> &Arc<Client> {
        &self.client
    }

    pub fn broker(&self) -> &Broker {
        &self.broker
    }

    /// Take a client identifier. The connection that had it ends; it is the
    /// answer, because its Will must come before what the new one publishes.
    pub fn join(&self, id: &str) -> Option<Arc<Client>> {
        let mut state = lock(&self.broker.state);
        let former = state
            .open
            .iter_mut()
            .find(|open| open.client.region == self.client.region && open.id.as_deref() == Some(id))
            .map(|open| {
                open.id = None;
                open.client.clone()
            });
        if let Some(connection) = state.find(&self.client) {
            connection.connected = true;
            connection.id = Some(id.into());
        }
        if let Some(former) = &former {
            former.end(End::refused("Another connection uses this client ID."));
        }
        former
    }
}

impl Drop for Seat {
    fn drop(&mut self) {
        let client = &self.client;
        lock(&self.broker.state)
            .open
            .retain(|open| !Arc::ptr_eq(&open.client, client));
        client.end(End::CLOSED);
        client.change(|out| out.served = true);
        self.broker.left.notify_waiters();
    }
}

fn lock<T>(state: &Mutex<T>) -> MutexGuard<'_, T> {
    state.lock().unwrap_or_else(PoisonError::into_inner)
}
