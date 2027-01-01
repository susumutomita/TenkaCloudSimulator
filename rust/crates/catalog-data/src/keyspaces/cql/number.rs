//! Whole numbers of any size, as varint and decimal hold them.

const CHUNK: u64 = 1_000_000_000;

/// A sign and the bytes of the magnitude, the highest first and none of them
/// a leading zero.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Whole {
    pub negative: bool,
    pub magnitude: Vec<u8>,
}
impl Whole {
    fn new(negative: bool, mut magnitude: Vec<u8>) -> Self {
        let zeros = magnitude.iter().take_while(|byte| **byte == 0).count();
        magnitude.drain(..zeros);
        Self {
            negative: negative && !magnitude.is_empty(),
            magnitude,
        }
    }

    /// Read a two's complement.
    pub fn read(bytes: &[u8]) -> Self {
        let negative = bytes.first().is_some_and(|byte| byte & 0x80 != 0);
        let mut magnitude = bytes.to_vec();
        if negative {
            negate(&mut magnitude);
        }
        Self::new(negative, magnitude)
    }

    /// The shortest two's complement.
    pub fn write(&self) -> Vec<u8> {
        let mut bytes = Vec::with_capacity(self.magnitude.len() + 1);
        bytes.push(0);
        bytes.extend_from_slice(&self.magnitude);
        if self.negative {
            negate(&mut bytes);
        }
        let sign = if self.negative { 0xff } else { 0 };
        let spare = bytes
            .windows(2)
            .take_while(|pair| pair[0] == sign && pair[1] & 0x80 == sign & 0x80)
            .count();
        bytes.drain(..spare);
        bytes
    }

    /// Read decimal digits after an optional minus sign.
    pub fn parse(text: &str) -> Option<Self> {
        let digits = text.strip_prefix('-').unwrap_or(text);
        if digits.is_empty() || !digits.bytes().all(|digit| digit.is_ascii_digit()) {
            return None;
        }
        let mut lowest_first = Vec::new();
        for digit in digits.bytes() {
            let mut carry = u32::from(digit - b'0');
            for byte in &mut lowest_first {
                let next = u32::from(*byte) * 10 + carry;
                *byte = next as u8;
                carry = next >> 8;
            }
            if carry > 0 {
                lowest_first.push(carry as u8);
            }
        }
        lowest_first.reverse();
        Some(Self::new(text.starts_with('-'), lowest_first))
    }

    /// The decimal digits of the magnitude. Empty for zero.
    pub fn digits(&self) -> String {
        let mut rest = self.magnitude.clone();
        let mut chunks = Vec::new();
        while rest.iter().any(|byte| *byte != 0) {
            let mut remainder = 0;
            for byte in &mut rest {
                let next = remainder << 8 | u64::from(*byte);
                *byte = (next / CHUNK) as u8;
                remainder = next % CHUNK;
            }
            chunks.push(remainder);
        }
        let mut digits = chunks.pop().map(|c| c.to_string()).unwrap_or_default();
        for chunk in chunks.iter().rev() {
            digits.push_str(&format!("{chunk:09}"));
        }
        digits
    }

    /// Whether the magnitude is more than 10 to the power of `zeros`.
    pub fn exceeds(&self, zeros: usize) -> bool {
        let digits = self.digits();
        digits.len() > zeros + 1
            || digits.len() == zeros + 1
                && digits
                    .bytes()
                    .zip(1..)
                    .any(|(digit, place)| digit != if place == 1 { b'1' } else { b'0' })
    }
}

fn negate(bytes: &mut [u8]) {
    let mut carry = true;
    for byte in bytes.iter_mut().rev() {
        let (next, over) = (!*byte).overflowing_add(u8::from(carry));
        *byte = next;
        carry = over;
    }
}
