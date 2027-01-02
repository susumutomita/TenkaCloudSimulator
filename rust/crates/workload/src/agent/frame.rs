//! What travels over the standard streams of the main process of a container:
//! an ID (4 bytes), a type (1 byte), a length (4 bytes) and data.
//! internal/aws/build_agent.cjs is the other side.
use serde::Serialize;
use std::collections::BTreeMap;
use tokio::io::{AsyncRead, AsyncReadExt};

const LARGEST: u32 = 1 << 20;

pub struct Frame {
    pub id: u32,
    pub kind: u8,
    pub data: Vec<u8>,
}

pub fn encode(id: u32, kind: u8, parts: &[&[u8]]) -> Vec<u8> {
    let size: usize = parts.iter().map(|part| part.len()).sum();
    let mut frame = Vec::with_capacity(9 + size);
    frame.extend_from_slice(&id.to_be_bytes());
    frame.push(kind);
    frame.extend_from_slice(&(size as u32).to_be_bytes());
    for part in parts {
        frame.extend_from_slice(part);
    }
    frame
}

/// The next frame, or nothing when the stream ends or is no stream of frames.
pub async fn read(from: &mut (impl AsyncRead + Unpin)) -> Option<Frame> {
    let id = from.read_u32().await.ok()?;
    let kind = from.read_u8().await.ok()?;
    let size = from.read_u32().await.ok()?;
    if size > LARGEST {
        return None;
    }
    let mut data = vec![0; size as usize];
    from.read_exact(&mut data).await.ok()?;
    Some(Frame { id, kind, data })
}

#[derive(Serialize)]
pub struct Config<'a> {
    pub ports: &'a [u16],
    pub ca: &'a str,
    /// The certificate database of browsers in Base64, or nothing.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub browser: String,
}

pub type Environment = BTreeMap<String, String>;

#[derive(Serialize)]
pub struct Script<'a> {
    pub shell: &'a str,
    pub script: &'a str,
    pub env: Option<&'a Environment>,
}

#[derive(Serialize)]
pub struct FileHead<'a> {
    pub path: &'a str,
    pub mode: u32,
    pub directory: bool,
}

/// Names that lead to the loopback of the container, and ports that are open
/// there, for one target.
#[derive(Debug, PartialEq, Serialize)]
pub struct Places<'a> {
    pub names: Vec<&'a str>,
    pub ports: Vec<u16>,
    pub target: usize,
}

impl<'a> Places<'a> {
    /// An address is a host name, or a host with a port.
    pub fn new(addresses: &'a [String], target: usize) -> Self {
        let mut places = Self {
            names: Vec::new(),
            ports: Vec::new(),
            target,
        };
        for address in addresses {
            match address.split_once(':') {
                None => places.names.push(address),
                Some((_, port)) => places.ports.extend(port.parse::<u16>().ok()),
            }
        }
        places
    }
}
