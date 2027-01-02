//! The log of a build. `Book` splits the output into events and keeps hidden
//! values out of them. `Log` sends the events in order.
use crate::agent::{Output, Written};
use std::{
    sync::{Arc, Mutex, MutexGuard},
    time::Duration,
};

const LINE: usize = 64 << 10;
const BATCH: usize = 256 << 10;
const DELAY: Duration = Duration::from_secs(1);

#[derive(Clone, Debug, PartialEq)]
pub struct Event {
    /// Milliseconds since 1970.
    pub time: i64,
    pub message: String,
}

#[derive(Default)]
pub struct Book {
    partial: Vec<u8>,
    hidden: Vec<String>,
    events: Vec<Event>,
    size: usize,
}

fn replace(data: &[u8], from: &[u8], to: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(data.len());
    let mut rest = data;
    while !rest.is_empty() {
        if let Some(tail) = rest.strip_prefix(from) {
            out.extend_from_slice(to);
            rest = tail;
        } else {
            out.push(rest[0]);
            rest = &rest[1..];
        }
    }
    out
}

impl Book {
    /// Keep a value out of the log from now on.
    pub fn hide(&mut self, value: &str) {
        let value = value.trim_end_matches(['\r', '\n']);
        for line in value.split_inclusive('\n') {
            let line = line.trim_end_matches(['\r', '\n']);
            // A brace of a JSON document is no secret, and the log is full of them.
            let telling = line == value || line.contains(char::is_alphanumeric);
            if !line.is_empty() && telling && !self.hidden.iter().any(|known| known == line) {
                self.hidden.push(line.into());
            }
        }
        // A longer value may contain a shorter one.
        self.hidden
            .sort_by_key(|value| std::cmp::Reverse(value.len()));
    }

    fn mask_bytes(&self, mut text: Vec<u8>) -> Vec<u8> {
        for value in &self.hidden {
            let value = value.as_bytes();
            if text.windows(value.len()).any(|part| part == value) {
                text = replace(&text, value, b"***");
            }
        }
        text
    }

    pub fn mask(&self, text: &str) -> String {
        let text = self.mask_bytes(text.as_bytes().to_vec());
        String::from_utf8_lossy(&text).into_owned()
    }

    fn add(&mut self, text: Vec<u8>, now: i64) {
        let text = self.mask_bytes(text);
        self.size += text.len() + 64;
        self.events.push(Event {
            time: now,
            message: valid(&text),
        });
    }

    pub fn write(&mut self, data: &[u8], now: i64) {
        self.partial.extend_from_slice(data);
        // A line that is too long is cut. A hidden value must not leave in two
        // halves, so the cut waits until no value can cross it unseen.
        let enough = LINE + self.hidden.first().map_or(0, String::len);
        loop {
            let line = |partial: &[u8]| partial.iter().position(|b| *b == b'\n');
            let mut end = line(&self.partial);
            if end.is_some_and(|end| end > LINE) || end.is_none() && self.partial.len() >= enough {
                let whole = std::mem::take(&mut self.partial);
                self.partial = self.mask_bytes(whole);
                end = line(&self.partial);
            }
            if end.is_none() && self.partial.len() < enough {
                return;
            }
            let end = end.filter(|end| *end <= LINE).unwrap_or(LINE - 1);
            let rest = self.partial.split_off(end + 1);
            let text = std::mem::replace(&mut self.partial, rest);
            self.add(text, now);
        }
    }

    /// End an unfinished line.
    pub fn flush(&mut self, now: i64) {
        if !self.partial.is_empty() {
            self.write(b"\n", now);
        }
    }

    fn take(&mut self) -> Vec<Event> {
        self.size = 0;
        std::mem::take(&mut self.events)
    }
}

/// strings.ToValidUTF8: one replacement for a run of invalid bytes.
fn valid(text: &[u8]) -> String {
    let (mut out, mut broken) = (String::new(), false);
    for chunk in text.utf8_chunks() {
        if !chunk.valid().is_empty() {
            out.push_str(chunk.valid());
            broken = false;
        }
        if !chunk.invalid().is_empty() && !broken {
            out.push('\u{fffd}');
            broken = true;
        }
    }
    out
}

/// Sends one batch of events.
pub trait Deliver: Send + Sync {
    fn deliver(&self, events: Vec<Event>) -> Written<'_>;
    fn millis(&self) -> i64;
}

#[derive(Default)]
struct State {
    /// Counts the batches. A timer sends only the batch that it was set for.
    batch: u64,
    timed: bool,
}

struct Inner {
    book: Arc<Mutex<Book>>,
    state: Mutex<State>,
    /// Keeps the batches in order.
    sending: tokio::sync::Mutex<()>,
    to: Arc<dyn Deliver>,
    enabled: bool,
}

#[derive(Clone)]
pub struct Log(Arc<Inner>);

pub fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(|e| e.into_inner())
}

impl Log {
    /// A build without a log is not `enabled`, and its output goes nowhere.
    pub fn new(book: Arc<Mutex<Book>>, to: Arc<dyn Deliver>, enabled: bool) -> Self {
        Self(Arc::new(Inner {
            book,
            state: Mutex::default(),
            sending: tokio::sync::Mutex::default(),
            to,
            enabled,
        }))
    }

    async fn change(&self, change: impl FnOnce(&mut Book, i64)) {
        if !self.0.enabled {
            return;
        }
        let (full, waiting) = {
            let mut book = lock(&self.0.book);
            change(&mut book, self.0.to.millis());
            (book.size >= BATCH, !book.events.is_empty())
        };
        if full {
            return self.send().await;
        }
        let mut state = lock(&self.0.state);
        if waiting && !state.timed {
            state.timed = true;
            let (log, batch) = (self.clone(), state.batch);
            tokio::spawn(async move {
                tokio::time::sleep(DELAY).await;
                if lock(&log.0.state).batch == batch {
                    log.send().await;
                }
            });
        }
    }

    /// Write a whole line after the output so far.
    pub async fn line(&self, text: &str) {
        self.change(|book, now| {
            book.flush(now);
            book.write(format!("{text}\n").as_bytes(), now);
        })
        .await;
    }

    pub async fn flush(&self) {
        self.change(Book::flush).await;
    }

    async fn send(&self) {
        let _order = self.0.sending.lock().await;
        let events = {
            let mut state = lock(&self.0.state);
            state.batch += 1;
            state.timed = false;
            lock(&self.0.book).take()
        };
        if !events.is_empty() {
            self.0.to.deliver(events).await;
        }
    }

    pub async fn close(&self) {
        self.flush().await;
        self.send().await;
    }
}

impl Output for Log {
    fn write<'a>(&'a self, data: &'a [u8]) -> Written<'a> {
        Box::pin(self.change(move |book, now| book.write(data, now)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_hidden_value_never_leaves_in_two_halves() {
        let secret = "tidal-secret-0123456789";
        let mut book = Book::default();
        book.hide(&format!("{{\n{secret}\n}}\r\n"));
        assert_eq!(book.mask(&format!("{{ {secret} }}")), "{ *** }");
        // The value crosses the place where the line is cut, in two writes.
        let long = "x".repeat(LINE - 10);
        book.write(format!("{long}{}", &secret[..12]).as_bytes(), 1);
        assert!(book.events.is_empty());
        book.write(format!("{} and the rest", &secret[12..]).as_bytes(), 2);
        book.write(b"\xff\xfe!\n", 3);
        let text: String = book.take().into_iter().map(|e| e.message).collect();
        assert!(
            !text.contains("tidal") && !text.contains("6789"),
            "{}",
            &text[LINE - 20..]
        );
        assert!(text.contains("***") && text.ends_with("rest\u{fffd}!\n"));
        // Without a secret, a long line is cut at the limit.
        let mut plain = Book::default();
        plain.write(&[b'y'; 2 * LINE], 1);
        plain.flush(1);
        let sizes: Vec<_> = plain.take().iter().map(|e| e.message.len()).collect();
        assert_eq!(sizes, [LINE, LINE]);
    }
}
