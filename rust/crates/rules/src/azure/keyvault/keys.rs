//! The kinds of keys and the algorithms of each.
use super::{Refusal, Result, bad};
use alloc::{borrow::ToOwned, format, string::String, vec::Vec};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Curve {
    P256,
    P384,
    P521,
}

impl Curve {
    pub fn named(name: &str) -> Option<Self> {
        [Self::P256, Self::P384, Self::P521]
            .into_iter()
            .find(|curve| curve.name() == name)
    }

    pub fn name(self) -> &'static str {
        match self {
            Self::P256 => "P-256",
            Self::P384 => "P-384",
            Self::P521 => "P-521",
        }
    }

    /// The bytes of a coordinate, and of each half of a signature.
    pub fn bytes(self) -> usize {
        match self {
            Self::P256 => 32,
            Self::P384 => 48,
            Self::P521 => 66,
        }
    }
}

/// An RSA key of a size in bits, or a key on a curve.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Spec {
    Rsa(u32),
    Ec(Curve),
}

/// What a request for a new key says about its kind.
#[derive(Clone, Debug, Default)]
pub struct Wish<'a> {
    pub kty: Option<&'a str>,
    pub curve: Option<&'a str>,
    pub size: Option<i64>,
    pub exponent: Option<i64>,
    pub released: bool,
}

pub fn unsupported() -> Refusal {
    bad(
        "The simulator has the key types RSA with 2048, 3072 or 4096 bits and EC with the curves P-256, P-384 and P-521. It has no HSM key, no symmetric key and no curve P-256K.",
    )
}

/// An imported key that is not one key. It does not say why.
pub fn broken() -> Refusal {
    bad("The key is not a valid private key in the form of a JSON Web Key.")
}

/// A value that the key cannot sign, encrypt or decrypt. It does not say why.
pub fn misfit() -> Refusal {
    bad("The value does not fit this key and algorithm.")
}

impl Spec {
    pub fn rsa(bits: i64) -> Result<Self> {
        match bits {
            2048 | 3072 | 4096 => Ok(Self::Rsa(bits as u32)),
            _ => Err(unsupported()),
        }
    }

    pub fn new(wish: &Wish<'_>) -> Result<Self> {
        let Some(kty) = wish.kty else {
            return Err(bad("The key type kty is missing."));
        };
        let spec = match (kty, wish.curve, wish.size, wish.exponent) {
            ("RSA", None, size, _) => Self::rsa(size.unwrap_or(2048))?,
            ("EC", curve, None, None) => {
                Self::Ec(Curve::named(curve.unwrap_or("P-256")).ok_or_else(unsupported)?)
            }
            _ => return Err(unsupported()),
        };
        if wish.exponent.is_some_and(|e| e != 65537) {
            return Err(bad(
                "The simulator makes RSA keys with the public exponent 65537 only.",
            ));
        }
        if wish.released {
            return Err(bad(
                "The simulator has no exportable keys and no release policy.",
            ));
        }
        Ok(spec)
    }

    pub fn curve(self) -> Option<Curve> {
        match self {
            Self::Rsa(_) => None,
            Self::Ec(curve) => Some(curve),
        }
    }

    /// Check the operations that a key may do. Without a wish they are all
    /// that its type can do.
    pub fn operations(self, wanted: Option<Vec<String>>) -> Result<Vec<String>> {
        let able: &[&str] = match self {
            Self::Rsa(_) => &[
                "encrypt",
                "decrypt",
                "sign",
                "verify",
                "wrapKey",
                "unwrapKey",
            ],
            Self::Ec(_) => &["sign", "verify"],
        };
        let Some(wanted) = wanted else {
            return Ok(able.iter().map(|&name| name.to_owned()).collect());
        };
        for (i, name) in wanted.iter().enumerate() {
            if !able.contains(&name.as_str()) || wanted[..i].contains(name) {
                return Err(bad(format!(
                    "The operations of this key type are {}, each at most once.",
                    able.join(", ")
                )));
            }
        }
        Ok(wanted)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Hash {
    Sha1,
    Sha256,
    Sha384,
    Sha512,
}

impl Hash {
    pub fn bytes(self) -> usize {
        match self {
            Self::Sha1 => 20,
            Self::Sha256 => 32,
            Self::Sha384 => 48,
            Self::Sha512 => 64,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Signature {
    /// PKCS #1 v1.5; without a hash the value is signed as it is.
    Pkcs1(Option<Hash>),
    /// PSS with a salt as long as the hash.
    Pss(Hash),
    /// ECDSA, with the two numbers of the signature one after the other.
    Ecdsa(Curve),
}

/// The signature algorithm, if it fits the key and the length of the digest.
pub fn signature(name: &str, key: Spec, digest: usize) -> Result<Signature> {
    use Hash::{Sha256, Sha384, Sha512};
    let known = match name {
        "RS256" => Some((Signature::Pkcs1(Some(Sha256)), Some(Sha256))),
        "RS384" => Some((Signature::Pkcs1(Some(Sha384)), Some(Sha384))),
        "RS512" => Some((Signature::Pkcs1(Some(Sha512)), Some(Sha512))),
        "RSNULL" => Some((Signature::Pkcs1(None), None)),
        "PS256" => Some((Signature::Pss(Sha256), Some(Sha256))),
        "PS384" => Some((Signature::Pss(Sha384), Some(Sha384))),
        "PS512" => Some((Signature::Pss(Sha512), Some(Sha512))),
        "ES256" => Some((Signature::Ecdsa(Curve::P256), Some(Sha256))),
        "ES384" => Some((Signature::Ecdsa(Curve::P384), Some(Sha384))),
        "ES512" => Some((Signature::Ecdsa(Curve::P521), Some(Sha512))),
        _ => None,
    };
    known
        .filter(|(signature, hash)| {
            let curve = match signature {
                Signature::Ecdsa(curve) => Some(*curve),
                _ => None,
            };
            curve == key.curve() && hash.is_none_or(|hash| hash.bytes() == digest)
        })
        .map(|(signature, _)| signature)
        .ok_or_else(|| {
            bad("The algorithm is unknown, or does not fit the key or the length of the digest.")
        })
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Cipher {
    Pkcs1,
    /// With the same hash for the label and the mask.
    Oaep(Hash),
}

pub fn cipher(name: &str, key: Spec) -> Result<Cipher> {
    match (name, key) {
        ("RSA1_5", Spec::Rsa(_)) => Ok(Cipher::Pkcs1),
        ("RSA-OAEP", Spec::Rsa(_)) => Ok(Cipher::Oaep(Hash::Sha1)),
        ("RSA-OAEP-256", Spec::Rsa(_)) => Ok(Cipher::Oaep(Hash::Sha256)),
        _ => Err(bad("The algorithm is unknown or does not fit the key.")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::vec;

    #[test]
    fn only_software_keys_of_the_served_sizes_are_made() {
        let make = |kty, curve, size, exponent| {
            Spec::new(&Wish {
                kty: Some(kty),
                curve,
                size,
                exponent,
                released: false,
            })
        };
        assert_eq!(make("RSA", None, None, Some(65537)), Ok(Spec::Rsa(2048)));
        assert_eq!(make("RSA", None, Some(4096), None), Ok(Spec::Rsa(4096)));
        assert_eq!(make("EC", None, None, None), Ok(Spec::Ec(Curve::P256)));
        for (kty, curve, size, exponent) in [
            ("RSA", Some("P-256"), None, None),
            ("RSA", None, Some(1024), None),
            ("RSA", None, Some(2048 + (1 << 32)), None),
            ("RSA", None, None, Some(3)),
            ("EC", Some("P-256K"), None, None),
            ("EC", None, Some(256), None),
            ("EC", None, None, Some(65537)),
            ("EC-HSM", None, None, None),
            ("oct", None, None, None),
        ] {
            assert!(make(kty, curve, size, exponent).is_err(), "{kty} {curve:?}");
        }
        assert!(Spec::new(&Wish::default()).is_err());
    }

    #[test]
    fn each_type_has_its_operations_and_algorithms() {
        let (rsa, ec) = (Spec::Rsa(2048), Spec::Ec(Curve::P521));
        assert_eq!(rsa.operations(None).unwrap().len(), 6);
        assert_eq!(ec.operations(Some(vec![])), Ok(vec![]));
        assert!(ec.operations(Some(vec!["encrypt".into()])).is_err());
        assert!(
            rsa.operations(Some(vec!["sign".into(), "sign".into()]))
                .is_err()
        );
        assert_eq!(
            signature("ES512", ec, 64),
            Ok(Signature::Ecdsa(Curve::P521))
        );
        assert_eq!(signature("RSNULL", rsa, 5), Ok(Signature::Pkcs1(None)));
        for (name, key, digest) in [
            ("ES512", rsa, 64),
            ("ES256", ec, 32),
            ("RS256", ec, 32),
            ("RS256", rsa, 31),
            ("none", rsa, 32),
        ] {
            assert!(signature(name, key, digest).is_err(), "{name}");
        }
        assert!(cipher("RSA-OAEP", ec).is_err() && cipher("RS256", rsa).is_err());
    }
}
