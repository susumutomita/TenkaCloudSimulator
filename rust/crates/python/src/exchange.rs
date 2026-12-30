//! A single bounded reply channel per invocation. The embedding service
//! chooses the handler and authority before any guest code runs.
use crate::wasi::Instant;

#[cfg(not(target_family = "wasm"))]
pub type Exchange = Box<dyn FnMut(&[u8], Instant) -> anyhow::Result<Vec<u8>> + Send>;
const CALL: &[u8] = b"\x1eTCSIM_CALL ";
pub(crate) const RESULT: &[u8] = b"\x1eTCSIM_RESULT ";
pub(crate) const MAX_OUTPUT: usize = 256 << 10;
const MESSAGE: usize = 64 << 10;
const TOTAL: usize = 1 << 20;
#[cfg(not(target_family = "wasm"))]
const FAILURE: &[u8] =
    br#"{"error":{"code":"CapabilityFailure","message":"Local capability request failed."}}"#;

pub(crate) struct Channel {
    #[cfg(not(target_family = "wasm"))]
    call: Exchange,
    #[cfg(target_family = "wasm")]
    pub request: Option<Vec<u8>>,
    pub pending: Vec<u8>,
    pub reply: Option<Vec<u8>>,
    calls: usize,
    total: usize,
    pub failed: bool,
}
impl Channel {
    pub fn new(#[cfg(not(target_family = "wasm"))] call: Exchange) -> Self {
        Self {
            #[cfg(not(target_family = "wasm"))]
            call,
            #[cfg(target_family = "wasm")]
            request: None,
            pending: vec![],
            reply: None,
            calls: 0,
            total: 0,
            failed: false,
        }
    }
    fn accept(&mut self, data: &[u8]) -> Result<(), ()> {
        self.total += data.len();
        if data.len() > MESSAGE
            || self.total > TOTAL
            || serde_json::from_slice::<serde::de::IgnoredAny>(data).is_err()
        {
            return Err(());
        }
        Ok(())
    }
    pub(crate) fn respond(&mut self, mut response: Vec<u8>) -> Result<(), ()> {
        self.accept(&response)?;
        if self.reply.is_some() {
            return Err(());
        }
        compact(&mut response);
        response.push(b'\n');
        self.reply = Some(response);
        Ok(())
    }
    #[cfg(not(target_family = "wasm"))]
    fn dispatch(&mut self, request: &[u8], deadline: Instant) -> Result<(), ()> {
        let response = (self.call)(request, deadline).unwrap_or_else(|_| FAILURE.to_vec());
        self.respond(response)
    }
    #[cfg(target_family = "wasm")]
    fn dispatch(&mut self, request: &[u8], _: Instant) -> Result<(), ()> {
        if self.request.is_some() || self.reply.is_some() {
            return Err(());
        }
        self.request = Some(request.to_vec());
        Ok(())
    }
    fn push(&mut self, data: &[u8], stdout: &mut Vec<u8>, deadline: Instant) -> Result<(), ()> {
        if self.failed {
            return Err(());
        }
        for &b in data {
            self.pending.push(b);
            if self.pending.len() > MAX_OUTPUT
                || (b != b'\n'
                    && self.pending.len() > CALL.len() + MESSAGE
                    && self.pending.starts_with(CALL))
            {
                return Err(());
            }
            if b != b'\n' {
                continue;
            }
            let line = std::mem::take(&mut self.pending);
            if let Some(body) = line.strip_prefix(CALL) {
                self.calls += 1;
                if self.calls > 128 {
                    return Err(());
                }
                let request = &body[..body.len() - 1];
                self.accept(request)?;
                self.dispatch(request, deadline)?;
            } else {
                append(stdout, &line)?;
            }
        }
        Ok(())
    }
    pub fn write(&mut self, data: &[u8], stdout: &mut Vec<u8>, deadline: Instant) -> bool {
        self.failed = self.push(data, stdout, deadline).is_err();
        !self.failed
    }
    pub fn finish(&self, stdout: &mut Vec<u8>) -> bool {
        !self.failed && !self.pending.starts_with(CALL) && append(stdout, &self.pending).is_ok()
    }
}
// The bootstrap reads one line per reply. Strip JSON whitespace only after
// validating and charging the original bytes. Preserve escapes and numbers
// verbatim, including numeric tokens outside the native integer range.
fn compact(response: &mut Vec<u8>) {
    let mut quoted = false;
    let mut escaped = false;
    response.retain(|&byte| {
        if escaped {
            escaped = false;
        } else if byte == b'"' {
            quoted = !quoted;
        } else if quoted {
            escaped = byte == b'\\';
        } else if matches!(byte, b' ' | b'\t' | b'\r' | b'\n') {
            return false;
        }
        true
    });
}

fn append(out: &mut Vec<u8>, data: &[u8]) -> Result<(), ()> {
    if out.len() + data.len() > MAX_OUTPUT {
        return Err(());
    }
    out.extend_from_slice(data);
    Ok(())
}
pub(crate) fn tail(out: &[u8], pending: &[u8], errors: &[u8]) -> Vec<u8> {
    let mut text = out.to_vec();
    text.extend_from_slice(&pending[..pending.len().min(MAX_OUTPUT - out.len())]);
    let mut logs = Vec::new();
    for stream in [&text[..], errors] {
        for line in stream.split_inclusive(|b| *b == b'\n') {
            let end = [CALL, RESULT]
                .iter()
                .filter_map(|marker| line.windows(marker.len()).position(|w| w == *marker))
                .min()
                .unwrap_or(line.len());
            logs.extend_from_slice(&line[..end]);
        }
    }
    logs.split_off(logs.len().saturating_sub(4096))
}
#[cfg(all(test, not(target_family = "wasm")))]
mod tests {
    use super::*;
    #[test]
    fn split_calls_and_failure() {
        let mut c = Channel::new(Box::new(|_, _| anyhow::bail!("private detail")));
        let mut out = vec![];
        #[expect(clippy::disallowed_methods, reason = "native test deadline")]
        let d = Instant::now();
        assert!(c.write(b"ok\n\x1eTCS", &mut out, d));
        assert!(c.write(b"IM_CALL {}\n", &mut out, d));
        assert_eq!(out, b"ok\n");
        assert_eq!(
            c.reply.as_deref(),
            Some([FAILURE, b"\n"].concat().as_slice())
        );
        assert!(!c.write(b"\x1eTCSIM_CALL {}\n", &mut out, d));
        assert!(!c.finish(&mut out));
    }
    #[test]
    fn pretty_reply_is_one_line_without_reencoding_tokens() {
        let pretty = br#"
            {
                "text": "  spaces \\ \" in string \n\t ",
                "numbers": [ -0.0e+3, 123456789012345678901234567890 ],
                "text": "end\\"
            }
        "#;
        let mut c = Channel::new(Box::new(move |_, _| Ok(pretty.to_vec())));
        #[expect(clippy::disallowed_methods, reason = "native test deadline")]
        let d = Instant::now();
        assert!(c.write(b"\x1eTCSIM_CALL {}\n", &mut vec![], d));
        let expected = br#"{"text":"  spaces \\ \" in string \n\t ","numbers":[-0.0e+3,123456789012345678901234567890],"text":"end\\"}
"#;
        assert_eq!(c.reply.as_deref(), Some(expected.as_slice()));
        assert_eq!(c.total, 2 + pretty.len());
    }
    #[test]
    fn reply_limits_and_validation_precede_compaction() {
        #[expect(clippy::disallowed_methods, reason = "native test deadline")]
        let d = Instant::now();
        for (bytes, used) in [
            ([vec![b' '; MESSAGE], b"0".to_vec()].concat(), 0),
            (b" 0 ".to_vec(), TOTAL - 4),
            (b"1\n2".to_vec(), 0),
        ] {
            let mut c = Channel::new(Box::new(move |_, _| Ok(bytes.clone())));
            c.total = used;
            assert!(!c.write(b"\x1eTCSIM_CALL {}\n", &mut vec![], d));
            assert!(c.reply.is_none());
        }
    }
    #[test]
    fn tail_hides_interrupted_frames() {
        assert_eq!(
            tail(
                b"old\nlog\x1eTCS",
                b"IM_CALL private",
                b"err\x1eTCSIM_RESULT partial"
            ),
            b"old\nlogerr"
        );
    }
}
