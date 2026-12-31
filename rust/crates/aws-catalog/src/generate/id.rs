use anyhow::{Result, bail, ensure};
use std::fmt::Write;

pub trait Entropy {
    fn fill(&mut self, bytes: &mut [u8]) -> Result<()>;
}
#[derive(Debug)]
pub struct Generator<'a> {
    kind: &'a str,
    size: usize,
    prefix: &'a str,
}

impl<'a> Generator<'a> {
    pub fn parse(text: &'a str) -> Result<Self> {
        let (kind, rest) = text.split_once(':').unwrap_or((text, ""));
        let (size, prefix) = match kind {
            "name" => (0, ""),
            "uuid" => (16, rest),
            "digits" => {
                let n = rest.parse::<usize>().unwrap_or_default();
                ensure!(
                    (4..=32).contains(&n),
                    "digits identifier generator needs a 4-32 character size"
                );
                (n, "")
            }
            "alnum" | "hex" | "base32" => {
                let (digits, prefix) = rest.split_once(':').unwrap_or((rest, ""));
                let n = digits.parse::<usize>().unwrap_or_default();
                ensure!(
                    (4..=64).contains(&n),
                    "identifier generator needs a 4-64 character size"
                );
                (n, prefix)
            }
            _ => bail!("unknown identifier generator {text}"),
        };
        Ok(Self { kind, size, prefix })
    }
    pub fn issue(&self, name: &str, entropy: &mut dyn Entropy) -> Result<String> {
        if self.kind == "name" {
            return Ok(name.to_owned());
        }
        let mut bytes = vec![0; self.size];
        entropy.fill(&mut bytes)?;
        let mut out = self.prefix.to_owned();
        if self.kind == "uuid" {
            bytes[6] = (bytes[6] & 15) | 64;
            bytes[8] = (bytes[8] & 63) | 128;
            for (i, b) in bytes.into_iter().enumerate() {
                if matches!(i, 4 | 6 | 8 | 10) {
                    out.push('-');
                }
                write!(&mut out, "{b:02x}")?;
            }
        } else {
            let alphabet: &[u8] = match self.kind {
                "digits" => b"0123456789",
                "hex" => b"0123456789abcdef",
                "alnum" => b"0123456789abcdefghijklmnopqrstuvwxyz",
                "base32" => b"abcdefghijklmnopqrstuvwxyz234567",
                _ => unreachable!(),
            };
            for b in bytes {
                out.push(alphabet[usize::from(b) % alphabet.len()] as char);
            }
        }
        Ok(out)
    }
}

pub(super) fn activation(entropy: &mut dyn Entropy) -> Result<String> {
    let mut bytes = [0; 8];
    entropy.fill(&mut bytes)?;
    Ok(bytes
        .into_iter()
        .enumerate()
        .map(|(i, b)| {
            b"abcdefghijklmnopqrstuvwxyz0123456789"[usize::from(b) % if i < 2 { 26 } else { 36 }]
                as char
        })
        .collect())
}

impl<F: FnMut(&mut [u8]) -> std::result::Result<(), String>> Entropy for F {
    fn fill(&mut self, bytes: &mut [u8]) -> Result<()> {
        self(bytes).map_err(anyhow::Error::msg)
    }
}
