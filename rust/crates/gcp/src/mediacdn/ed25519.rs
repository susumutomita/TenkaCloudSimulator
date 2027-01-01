//! Verification of Ed25519 signatures (RFC 8032), for the public keys that a
//! keyset holds. Every value here is public, so the time may depend on it. No
//! private key and no signing.
use sha2::{Digest, Sha512};
use std::ops::{Add, Mul, Neg, Sub};
use std::sync::LazyLock;

/// A number modulo 2^255-19 in five limbs of 51 bits, each a little above at
/// most.
#[derive(Clone, Copy)]
struct Field([u64; 5]);

const LOW: u64 = (1 << 51) - 1;

impl Field {
    const ZERO: Self = Self([0; 5]);
    const ONE: Self = Self([1, 0, 0, 0, 0]);

    fn small(value: u64) -> Self {
        Self([value, 0, 0, 0, 0])
    }

    fn carried(wide: [u128; 5]) -> Self {
        let mut out = [0; 5];
        let mut carry = 0;
        for (limb, sum) in out.iter_mut().zip(wide) {
            let sum = sum + carry;
            *limb = sum as u64 & LOW;
            carry = sum >> 51;
        }
        let first = u128::from(out[0]) + carry * 19;
        out[0] = first as u64 & LOW;
        out[1] += (first >> 51) as u64;
        Self(out)
    }

    /// The highest bit is not a part of the number.
    fn read(bytes: &[u8; 32]) -> Self {
        let word = |at: usize| {
            let mut word = [0; 8];
            word.copy_from_slice(&bytes[at..at + 8]);
            u64::from_le_bytes(word)
        };
        Self([
            word(0) & LOW,
            word(6) >> 3 & LOW,
            word(12) >> 6 & LOW,
            word(19) >> 1 & LOW,
            word(24) >> 12 & LOW,
        ])
    }

    fn bytes(self) -> [u8; 32] {
        let Self(mut limbs) = Self::carried(self.0.map(u128::from));
        // The quotient is 1 for a number from 2^255-19, else 0.
        let quotient = limbs.iter().fold(19, |carry, limb| (limb + carry) >> 51);
        limbs[0] += 19 * quotient;
        let mut out = [0; 32];
        let (mut held, mut bits, mut at, mut carry) = (0_u128, 0, 0, 0);
        for limb in limbs {
            let sum = limb + carry;
            carry = sum >> 51;
            held |= u128::from(sum & LOW) << bits;
            bits += 51;
            while bits >= 8 {
                out[at] = held as u8;
                (held, bits, at) = (held >> 8, bits - 8, at + 1);
            }
        }
        out[31] = held as u8;
        out
    }

    fn same(self, other: Self) -> bool {
        self.bytes() == other.bytes()
    }

    fn is_odd(self) -> bool {
        self.bytes()[0] & 1 == 1
    }

    /// The power with the exponent of 32 bytes that are ff between these two.
    fn power(self, lowest: u8, highest: u8) -> Self {
        let mut out = Self::ONE;
        for at in (0..32).rev() {
            let byte = match at {
                0 => lowest,
                31 => highest,
                _ => 0xff,
            };
            for bit in (0..8).rev() {
                out = out * out;
                if byte >> bit & 1 == 1 {
                    out = out * self;
                }
            }
        }
        out
    }

    fn inverse(self) -> Self {
        self.power(0xeb, 0x7f) // 2^255-21
    }
}

impl Add for Field {
    type Output = Self;
    fn add(self, other: Self) -> Self {
        let mut wide = self.0.map(u128::from);
        for (sum, limb) in wide.iter_mut().zip(other.0) {
            *sum += u128::from(limb);
        }
        Self::carried(wide)
    }
}

impl Neg for Field {
    type Output = Self;
    fn neg(self) -> Self {
        // Four times the modulus is above every limb.
        let mut wide = [(LOW as u128) << 2; 5];
        wide[0] -= 18 << 2;
        for (sum, limb) in wide.iter_mut().zip(self.0) {
            *sum -= u128::from(limb);
        }
        Self::carried(wide)
    }
}

impl Sub for Field {
    type Output = Self;
    fn sub(self, other: Self) -> Self {
        self + -other
    }
}

impl Mul for Field {
    type Output = Self;
    fn mul(self, other: Self) -> Self {
        let mut wide = [0; 5];
        for (i, a) in self.0.into_iter().enumerate() {
            for (j, b) in other.0.into_iter().enumerate() {
                // 2^255 is 19.
                let fold = if i + j < 5 { 1 } else { 19 };
                wide[(i + j) % 5] += u128::from(a) * u128::from(b) * fold;
            }
        }
        Self::carried(wide)
    }
}

/// A point in extended coordinates: x = X/Z, y = Y/Z and xy = T/Z.
#[derive(Clone, Copy)]
struct Point {
    x: Field,
    y: Field,
    z: Field,
    t: Field,
}

struct Curve {
    d: Field,
    /// A square root of -1.
    root: Field,
}

static CURVE: LazyLock<Curve> = LazyLock::new(|| Curve {
    d: -Field::small(121_665) * Field::small(121_666).inverse(),
    root: Field::small(2).power(0xfb, 0x1f), // 2^253-5
});
/// The point with y = 4/5 and an even x.
static BASE: LazyLock<Option<Point>> = LazyLock::new(|| {
    let mut bytes = [0x66; 32];
    bytes[0] = 0x58;
    Point::read(&bytes)
});

impl Point {
    const ZERO: Self = Self {
        x: Field::ZERO,
        y: Field::ONE,
        z: Field::ONE,
        t: Field::ZERO,
    };

    /// A y above the modulus is read like its rest, as crypto/ed25519 does.
    fn read(bytes: &[u8; 32]) -> Option<Self> {
        let y = Field::read(bytes);
        let (above, below) = (y * y - Field::ONE, CURVE.d * y * y + Field::ONE);
        let cube = below * below * below;
        let power = (above * cube * cube * below).power(0xfd, 0x0f); // 2^252-3
        let mut x = above * cube * power;
        if !(x * x * below).same(above) {
            x = x * CURVE.root;
        }
        if !(x * x * below).same(above) {
            return None;
        }
        if x.is_odd() != (bytes[31] >> 7 == 1) {
            x = -x;
        }
        Some(Self {
            x,
            y,
            z: Field::ONE,
            t: x * y,
        })
    }

    fn bytes(self) -> [u8; 32] {
        let inverse = self.z.inverse();
        let mut out = (self.y * inverse).bytes();
        out[31] |= u8::from((self.x * inverse).is_odd()) << 7;
        out
    }

    /// Complete for this curve, so it also doubles.
    fn plus(self, other: Self) -> Self {
        let a = (self.y - self.x) * (other.y - other.x);
        let b = (self.y + self.x) * (other.y + other.x);
        let c = self.t * other.t * (CURVE.d + CURVE.d);
        let d = self.z * other.z;
        let d = d + d;
        let (e, f, g, h) = (b - a, d - c, d + c, b + a);
        Self {
            x: e * f,
            y: g * h,
            z: f * g,
            t: e * h,
        }
    }
}

/// A number below 2^256 as four words, the lowest first.
type Scalar = [u64; 4];
/// 2^252 + 27742317777372353535851937790883648493.
const ORDER: Scalar = [0x5812_631a_5cf5_d3ed, 0x14de_f9de_a2f7_9cd6, 0, 1 << 60];

fn is_less(a: &Scalar, b: &Scalar) -> bool {
    a.iter().rev().lt(b.iter().rev())
}

fn bit(scalar: &Scalar, at: usize) -> bool {
    scalar[at / 64] >> (at % 64) & 1 == 1
}

fn words(bytes: &[u8]) -> Scalar {
    let mut out = [0; 4];
    for (i, byte) in bytes.iter().enumerate() {
        out[i / 8] |= u64::from(*byte) << (i % 8 * 8);
    }
    out
}

/// The rest of a number, the lowest byte first, modulo the order of the base.
fn reduced(number: &[u8]) -> Scalar {
    let mut out: Scalar = [0; 4];
    for byte in number.iter().rev() {
        for at in (0..8).rev() {
            let mut carry = u64::from(byte >> at & 1);
            for word in &mut out {
                let next = *word >> 63;
                *word = *word << 1 | carry;
                carry = next;
            }
            if !is_less(&out, &ORDER) {
                let mut borrow = false;
                for (word, order) in out.iter_mut().zip(ORDER) {
                    let (rest, first) = word.overflowing_sub(order);
                    let (rest, second) = rest.overflowing_sub(u64::from(borrow));
                    (*word, borrow) = (rest, first || second);
                }
            }
        }
    }
    out
}

/// Whether the public key verifies the signature of the message, with the same
/// answer as crypto/ed25519 of Go for keys and signatures of any form.
pub fn verify(key: &[u8], message: &[u8], signature: &[u8]) -> bool {
    let (Ok(key), Ok(signature)) = (<&[u8; 32]>::try_from(key), <&[u8; 64]>::try_from(signature))
    else {
        return false;
    };
    let (r, s) = signature.split_at(32);
    let s = words(s);
    let (Some(public), Some(base)) = (Point::read(key), *BASE) else {
        return false;
    };
    if !is_less(&s, &ORDER) {
        return false;
    }
    let mut hash = Sha512::new();
    hash.update(r);
    hash.update(key);
    hash.update(message);
    let k = reduced(&hash.finalize());
    let minus = Point {
        x: -public.x,
        t: -public.t,
        ..public
    };
    let both = base.plus(minus);
    let mut sum = Point::ZERO;
    for at in (0..253).rev() {
        sum = sum.plus(sum);
        sum = match (bit(&s, at), bit(&k, at)) {
            (true, true) => sum.plus(both),
            (true, false) => sum.plus(base),
            (false, true) => sum.plus(minus),
            (false, false) => sum,
        };
    }
    sum.bytes() == r
}

#[cfg(test)]
mod tests {
    use super::*;

    fn bytes(hex: &str) -> Vec<u8> {
        (0..hex.len() / 2)
            .map(|i| u8::from_str_radix(&hex[2 * i..2 * i + 2], 16).unwrap())
            .collect()
    }

    #[test]
    fn the_vectors_of_rfc_8032_verify_and_their_changes_do_not() {
        for (key, message, signature) in [
            (
                "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a",
                "",
                "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b",
            ),
            (
                "3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c",
                "72",
                "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00",
            ),
            (
                "fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025",
                "af82",
                "6291d657deec24024827e69c3abe01a30ce548a284743a445e3680d7db5ac3ac18ff9b538d16f290ae67f760984dc6594a7c15e9716ed28dc027beceea1ec40a",
            ),
        ] {
            let (key, message, signature) = (bytes(key), bytes(message), bytes(signature));
            assert!(verify(&key, &message, &signature));
            for at in 0..64 {
                let mut changed = signature.clone();
                changed[at] ^= 1 << (at % 8);
                assert!(!verify(&key, &message, &changed), "{at}");
            }
            assert!(!verify(&key, b"other", &signature));
            // The same number with the order added is not the canonical one.
            let (mut above, mut carry) = (signature.clone(), 0);
            for (i, byte) in above[32..].iter_mut().enumerate() {
                let order = (ORDER[i / 8] >> (i % 8 * 8)) as u8;
                let sum = u16::from(*byte) + u16::from(order) + carry;
                (*byte, carry) = (sum as u8, sum >> 8);
            }
            assert!(!verify(&key, &message, &above));
        }
    }
}
