//! The connection to one Ollama daemon on a numeric loopback address. It
//! opens no other address, resolves no name, follows no redirect, uses no
//! proxy and never logs what it sends or receives.
use crate::Options;
use std::{
    io::{ErrorKind, Read, Write},
    net::SocketAddr,
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_rules::startup::ollama_address;
use tenka_simulator::inference::{Backend, Error, Reason, Reply};

const URL: &str = "http://127.0.0.1:11434";
const HEAD: usize = 16 << 10;
/// One byte more than an answer may have, which shows that it is too long.
const BODY: usize = (1 << 20) + 1;
const CONNECT: Duration = Duration::from_secs(5);
/// How long a wait for the daemon goes on before it looks whether the client
/// has left.
const STEP: Duration = Duration::from_millis(100);

pub struct Ollama {
    address: SocketAddr,
    timeout: Duration,
    slots: u8,
    busy: AtomicU8,
}

/// The backend that the checked options select. None without one, and for the
/// Apple helper, which this build does not start.
pub fn backend(opts: &Options) -> Option<Ollama> {
    let given = |name: &str| opts.values(name).last().map(String::as_str);
    if given("bedrock-runtime-backend") != Some("ollama") {
        return None;
    }
    let nanos = given("bedrock-runtime-timeout").and_then(crate::duration_nanos);
    Some(Ollama {
        address: ollama_address(given("bedrock-ollama-url").unwrap_or(URL))?,
        timeout: nanos
            .and_then(|nanos| u64::try_from(nanos).ok())
            .map_or(Duration::from_secs(60), Duration::from_nanos),
        slots: given("bedrock-runtime-concurrency")
            .and_then(|slots| slots.parse().ok())
            .unwrap_or(2),
        busy: AtomicU8::new(0),
    })
}

/// Releases a slot when the generation ends in any way.
struct Slot<'a>(&'a AtomicU8);
impl Drop for Slot<'_> {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::AcqRel);
    }
}

#[expect(clippy::disallowed_types, reason = "native connection to the backend")]
type Socket = std::net::TcpStream;

/// One exchange with its deadline.
struct Exchange<'a> {
    socket: Socket,
    wait: Wait<'a>,
}

struct Wait<'a> {
    end: std::time::Instant,
    timeout: Duration,
    stopped: &'a dyn Fn() -> bool,
}

impl Wait<'_> {
    /// The time that is left, or why the exchange is over.
    #[expect(clippy::disallowed_methods, reason = "native deadline")]
    fn left(&self) -> Result<Duration, Error> {
        if (self.stopped)() {
            return Err(Error::Canceled);
        }
        let left = self
            .end
            .saturating_duration_since(std::time::Instant::now());
        if left.is_zero() {
            return Err(Error::Timeout(self.timeout));
        }
        Ok(left)
    }
}

/// An exchange that broke, or that has to end.
enum Broken {
    Ended(Error),
    Io,
}

impl Exchange<'_> {
    fn waited(error: &std::io::Error) -> bool {
        matches!(
            error.kind(),
            ErrorKind::WouldBlock | ErrorKind::TimedOut | ErrorKind::Interrupted
        )
    }

    fn step(&self) -> Result<(), Broken> {
        let step = self.wait.left().map_err(Broken::Ended)?.min(STEP);
        self.socket
            .set_read_timeout(Some(step))
            .and_then(|()| self.socket.set_write_timeout(Some(step)))
            .map_err(|_| Broken::Io)
    }

    fn send(&mut self, mut data: &[u8]) -> Result<(), Broken> {
        while !data.is_empty() {
            self.step()?;
            match self.socket.write(data) {
                Ok(0) => return Err(Broken::Io),
                Ok(sent) => data = &data[sent..],
                Err(error) if Self::waited(&error) => {}
                Err(_) => return Err(Broken::Io),
            }
        }
        Ok(())
    }

    /// Read more bytes. False at the end of the connection.
    fn receive(&mut self, data: &mut Vec<u8>) -> Result<bool, Broken> {
        let mut part = [0; 8 << 10];
        loop {
            self.step()?;
            match self.socket.read(&mut part) {
                Ok(0) => return Ok(false),
                Ok(read) => {
                    data.extend_from_slice(&part[..read]);
                    return Ok(true);
                }
                Err(error) if Self::waited(&error) => {}
                Err(_) => return Err(Broken::Io),
            }
        }
    }

    /// The head of the final response. What follows it stays in the buffer.
    fn head(&mut self, data: &mut Vec<u8>) -> Result<Head, Broken> {
        loop {
            match Head::read(data) {
                Ok(Some((head, length))) => {
                    data.drain(..length);
                    if head.status >= 200 {
                        return Ok(head);
                    }
                }
                Ok(None) if data.len() < HEAD && self.receive(data)? => {}
                _ => return Err(Broken::Io),
            }
        }
    }

    fn body(&mut self, framing: Framing, mut data: Vec<u8>) -> Result<Vec<u8>, Broken> {
        match framing {
            Framing::Length(length) => {
                let length = usize::try_from(length).unwrap_or(BODY).min(BODY);
                while data.len() < length {
                    if !self.receive(&mut data)? {
                        return Err(Broken::Io);
                    }
                }
                data.truncate(length);
                Ok(data)
            }
            Framing::Close => {
                while data.len() < BODY && self.receive(&mut data)? {}
                data.truncate(BODY);
                Ok(data)
            }
            Framing::Chunked => {
                let mut body = Vec::new();
                while body.len() < BODY {
                    let (start, length) = loop {
                        match httparse::parse_chunk_size(&data) {
                            Ok(httparse::Status::Complete(found)) => break found,
                            Ok(httparse::Status::Partial) if data.len() < BODY => {
                                if !self.receive(&mut data)? {
                                    return Err(Broken::Io);
                                }
                            }
                            _ => return Err(Broken::Io),
                        }
                    };
                    if length == 0 {
                        break;
                    }
                    let length = usize::try_from(length).unwrap_or(BODY).min(BODY);
                    // Each chunk ends in a line break of its own.
                    while data.len() < start + length + 2 {
                        if !self.receive(&mut data)? {
                            return Err(Broken::Io);
                        }
                    }
                    body.extend_from_slice(&data[start..start + length]);
                    data.drain(..start + length + 2);
                }
                body.truncate(BODY);
                Ok(body)
            }
        }
    }
}

enum Framing {
    Length(u64),
    Chunked,
    Close,
}

struct Head {
    status: u16,
    media: String,
    framing: Framing,
}
impl Head {
    /// Read a complete head and its length. None when more bytes are needed.
    fn read(data: &[u8]) -> Result<Option<(Self, usize)>, ()> {
        let mut headers = [httparse::EMPTY_HEADER; 64];
        let mut response = httparse::Response::new(&mut headers);
        let length = match response.parse(data) {
            Ok(httparse::Status::Complete(length)) => length,
            Ok(httparse::Status::Partial) => return Ok(None),
            Err(_) => return Err(()),
        };
        let header = |name: &str| {
            response
                .headers
                .iter()
                .find(|header| header.name.eq_ignore_ascii_case(name))
                .map(|header| std::str::from_utf8(header.value).unwrap_or_default().trim())
        };
        let status = response.code.ok_or(())?;
        let framing = match (header("transfer-encoding"), header("content-length")) {
            _ if matches!(status, 204 | 304) => Framing::Length(0),
            (Some(coding), _) if coding.eq_ignore_ascii_case("chunked") => Framing::Chunked,
            (Some(_), _) => return Err(()),
            (None, Some(length)) => Framing::Length(length.parse().map_err(|_| ())?),
            (None, None) => Framing::Close,
        };
        let media = header("content-type").unwrap_or_default().to_owned();
        let head = Self {
            status,
            media,
            framing,
        };
        Ok(Some((head, length)))
    }
}

impl Backend for Ollama {
    #[expect(
        clippy::disallowed_methods,
        clippy::disallowed_types,
        reason = "native deadline and connection"
    )]
    fn chat(&self, body: &[u8], stopped: &dyn Fn() -> bool) -> Result<Reply, Error> {
        // A full gate refuses at once. It never queues work.
        let slot = Slot(&self.busy);
        if self.busy.fetch_add(1, Ordering::AcqRel) >= self.slots {
            return Err(Error::SlotsBusy(self.slots));
        }
        let wait = Wait {
            end: std::time::Instant::now() + self.timeout,
            timeout: self.timeout,
            stopped,
        };
        let socket = Socket::connect_timeout(&self.address, CONNECT.min(wait.left()?));
        let Ok(socket) = socket else {
            wait.left()?;
            return Err(Error::Unavailable);
        };
        let mut exchange = Exchange { socket, wait };
        let head = format!(
            "POST /api/chat HTTP/1.1\r\nHost: {}\r\nContent-Type: application/json\r\nAccept: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
            self.address,
            body.len()
        );
        let mut data = Vec::new();
        let broken = |broken, otherwise| match broken {
            Broken::Ended(error) => error,
            Broken::Io => otherwise,
        };
        // A daemon may refuse a request before it has read all of it.
        if let Err(Broken::Ended(error)) = exchange
            .send(head.as_bytes())
            .and_then(|()| exchange.send(body))
        {
            return Err(error);
        }
        let head = exchange
            .head(&mut data)
            .map_err(|error| broken(error, Error::Unavailable))?;
        let unread = Error::Backend(head.status, Reason::Unread);
        let body = exchange
            .body(head.framing, data)
            .map_err(|error| broken(error, unread))?;
        drop(slot);
        Ok(Reply {
            status: head.status,
            media: head.media,
            body,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::cell::Cell;

    #[test]
    #[expect(clippy::disallowed_types, reason = "a silent daemon")]
    fn a_client_that_leaves_ends_the_wait_and_frees_the_slot() {
        let silent = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let ollama = Ollama {
            address: silent.local_addr().unwrap(),
            timeout: Duration::from_secs(60),
            slots: 1,
            busy: AtomicU8::new(0),
        };
        let looks = Cell::new(0);
        let left = || looks.replace(looks.get() + 1) > 5;
        assert_eq!(ollama.chat(b"{}", &left).err(), Some(Error::Canceled));
        assert_eq!(ollama.busy.load(Ordering::Acquire), 0);
    }
}
