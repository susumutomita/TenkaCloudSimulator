use super::*;
use sha2::{Digest, Sha256};
const HEADER: u32 = 116;
pub(super) const INPUT: &str = "input_stream_data";
pub(super) const OUTPUT: &str = "output_stream_data";
pub(super) const ACK: &str = "acknowledge";
pub(super) const CLOSED: &str = "channel_closed";
pub(super) struct Message {
    pub kind: String,
    pub sequence: i64,
    pub flags: u64,
    pub payload_type: u32,
    pub payload: Vec<u8>,
    created: i64,
    id: [u8; 16],
}
impl Message {
    pub fn new(
        host: &dyn Host,
        kind: &str,
        sequence: i64,
        payload_type: u32,
        payload: &[u8],
    ) -> Result<Self> {
        let mut id = [0u8; 16];
        host.random(&mut id).map_err(anyhow::Error::msg)?;
        id[6] = (id[6] & 15) | 64;
        id[8] = (id[8] & 63) | 128;
        Ok(Self {
            kind: kind.into(),
            sequence,
            payload_type,
            payload: payload.to_vec(),
            created: host.unix_millis(),
            id,
            flags: 0,
        })
    }
    pub fn id(&self) -> String {
        let raw = format!("{:032x}", u128::from_be_bytes(self.id));
        format!(
            "{}-{}-{}-{}-{}",
            &raw[..8],
            &raw[8..12],
            &raw[12..16],
            &raw[16..20],
            &raw[20..]
        )
    }
    pub fn encode(&self) -> Result<Vec<u8>> {
        ensure!(self.kind.len() <= 32, INVALID);
        let mut out = Vec::with_capacity(120 + self.payload.len());
        out.extend(HEADER.to_be_bytes());
        out.extend_from_slice(self.kind.as_bytes());
        out.resize(36, b' ');
        out.extend(1u32.to_be_bytes());
        out.extend(self.created.to_be_bytes());
        out.extend(self.sequence.to_be_bytes());
        out.extend(self.flags.to_be_bytes());
        out.extend_from_slice(&self.id[8..]);
        out.extend_from_slice(&self.id[..8]);
        out.extend_from_slice(&Sha256::digest(&self.payload));
        out.extend(self.payload_type.to_be_bytes());
        out.extend(u32::try_from(self.payload.len())?.to_be_bytes());
        out.extend_from_slice(&self.payload);
        Ok(out)
    }
    pub fn decode(raw: &[u8]) -> Result<Self> {
        ensure!(raw.len() >= 120, INVALID);
        let word = |n: usize| u32::from_be_bytes(raw[n..n + 4].try_into().unwrap());
        ensure!(
            word(0) == HEADER && word(116) as usize == raw.len() - 120,
            INVALID
        );
        let payload = &raw[120..];
        ensure!(Sha256::digest(payload)[..] == raw[80..112], INVALID);
        let mut id = [0u8; 16];
        id[8..].copy_from_slice(&raw[64..72]);
        id[..8].copy_from_slice(&raw[72..80]);
        Ok(Self {
            kind: std::str::from_utf8(&raw[4..36])?
                .trim_matches([' ', '\0'])
                .into(),
            sequence: i64::from_be_bytes(raw[48..56].try_into().unwrap()),
            flags: u64::from_be_bytes(raw[56..64].try_into().unwrap()),
            payload_type: word(112),
            payload: payload.to_vec(),
            id,
            created: i64::from_be_bytes(raw[40..48].try_into().unwrap()),
        })
    }
    pub fn acknowledgement(&self, host: &dyn Host) -> Result<Vec<u8>> {
        let payload = json!({"AcknowledgedMessageType":self.kind,"AcknowledgedMessageId":self.id(),
 "AcknowledgedMessageSequenceNumber":self.sequence,"IsSequentialMessage":true});
        let mut reply = Self::new(host, ACK, 0, 0, &serde_json::to_vec(&payload)?)?;
        reply.flags = 3;
        reply.encode()
    }
}
