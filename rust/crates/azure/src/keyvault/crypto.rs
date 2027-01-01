//! Software keys: make, read, store, sign and encrypt. This is the only module
//! of the service that knows the cryptographic library.
use openssl::{
    bn::{BigNum, BigNumContext, BigNumRef},
    ec::{EcGroup, EcKey, EcPoint},
    ecdsa::EcdsaSig,
    error::ErrorStack,
    md::{Md, MdRef},
    nid::Nid,
    pkey::{PKey, Private},
    pkey_ctx::PkeyCtx,
    rsa::{Padding, Rsa},
    sign::RsaPssSaltlen,
};
use tenka_sim_rules::azure::keyvault::keys::{Cipher, Curve, Hash, Signature, Spec};

/// The library could not do it. It does not say why, because the reason can
/// tell something about a value.
#[derive(Debug)]
pub struct Failed;
impl From<ErrorStack> for Failed {
    fn from(_: ErrorStack) -> Self {
        Self
    }
}
type Result<T> = std::result::Result<T, Failed>;

/// The public numbers of a key. Those of an RSA key have no zeros at the start,
/// the coordinates have the length of the curve.
pub enum Public {
    Rsa {
        n: Vec<u8>,
        e: Vec<u8>,
    },
    Ec {
        curve: Curve,
        x: Vec<u8>,
        y: Vec<u8>,
    },
}

/// The numbers of a private RSA key. The last three follow from the others, and
/// count only when all of them are there.
pub struct RsaNumbers {
    pub n: Vec<u8>,
    pub e: Vec<u8>,
    pub d: Vec<u8>,
    pub p: Vec<u8>,
    pub q: Vec<u8>,
    pub crt: Option<[Vec<u8>; 3]>,
}

pub struct Key(PKey<Private>);

fn group(curve: Curve) -> Result<EcGroup> {
    Ok(EcGroup::from_curve_name(match curve {
        Curve::P256 => Nid::X9_62_PRIME256V1,
        Curve::P384 => Nid::SECP384R1,
        Curve::P521 => Nid::SECP521R1,
    })?)
}

fn digest(hash: Hash) -> &'static MdRef {
    match hash {
        Hash::Sha1 => Md::sha1(),
        Hash::Sha256 => Md::sha256(),
        Hash::Sha384 => Md::sha384(),
        Hash::Sha512 => Md::sha512(),
    }
}

/// The number in exactly so many bytes.
fn padded(number: &BigNumRef, bytes: usize) -> Result<Vec<u8>> {
    let bytes = i32::try_from(bytes).map_err(|_| Failed)?;
    Ok(number.to_vec_padded(bytes)?)
}

impl Key {
    pub fn generate(spec: Spec) -> Result<Self> {
        Ok(Self(match spec {
            Spec::Rsa(bits) => PKey::from_rsa(Rsa::generate(bits)?)?,
            Spec::Ec(curve) => {
                let group = group(curve)?;
                PKey::from_ec_key(EcKey::generate(&group)?)?
            }
        }))
    }

    /// The stored form: PKCS #8 in DER.
    pub fn read(stored: &[u8]) -> Result<Self> {
        Ok(Self(PKey::private_key_from_pkcs8(stored)?))
    }

    pub fn store(&self) -> Result<Vec<u8>> {
        Ok(self.0.private_key_to_pkcs8()?)
    }

    /// Fails unless the numbers are those of one sound key.
    pub fn from_rsa(numbers: &RsaNumbers) -> Result<Self> {
        let number = |bytes: &[u8]| BigNum::from_slice(bytes);
        let (n, e, d) = (
            number(&numbers.n)?,
            number(&numbers.e)?,
            number(&numbers.d)?,
        );
        let (p, q) = (number(&numbers.p)?, number(&numbers.q)?);
        let [dp, dq, qi] = match &numbers.crt {
            Some([dp, dq, qi]) => [number(dp)?, number(dq)?, number(qi)?],
            None => derive(&d, &p, &q)?,
        };
        check_rsa(&n, &e, &d, [&p, &q], [&dp, &dq, &qi])?;
        let key = Rsa::from_private_components(n, e, d, p, q, dp, dq, qi)?;
        Ok(Self(PKey::from_rsa(key)?))
    }

    /// Fails unless the point belongs to the secret number. Each has the length
    /// of the curve.
    pub fn from_ec(curve: Curve, x: &[u8], y: &[u8], secret: &[u8]) -> Result<Self> {
        let group = group(curve)?;
        let mut context = BigNumContext::new()?;
        let mut order = BigNum::new()?;
        group.order(&mut order, &mut context)?;
        let secret = BigNum::from_slice(secret)?;
        if secret.num_bits() == 0 || *secret >= *order {
            return Err(Failed);
        }
        let mut point = EcPoint::new(&group)?;
        point.mul_generator2(&group, &secret, &mut context)?;
        let key = EcKey::from_private_components(&group, &secret, &point)?;
        let key = Self(PKey::from_ec_key(key)?);
        match key.public()? {
            Public::Ec { x: a, y: b, .. } if a == x && b == y => Ok(key),
            _ => Err(Failed),
        }
    }

    pub fn spec(&self) -> Result<Spec> {
        if self.0.rsa().is_ok() {
            return Ok(Spec::Rsa(self.0.bits()));
        }
        let key = self.0.ec_key()?;
        let curve = match key.group().curve_name() {
            Some(Nid::X9_62_PRIME256V1) => Curve::P256,
            Some(Nid::SECP384R1) => Curve::P384,
            Some(Nid::SECP521R1) => Curve::P521,
            _ => return Err(Failed),
        };
        Ok(Spec::Ec(curve))
    }

    pub fn public(&self) -> Result<Public> {
        let Spec::Ec(curve) = self.spec()? else {
            let key = self.0.rsa()?;
            return Ok(Public::Rsa {
                n: key.n().to_vec(),
                e: key.e().to_vec(),
            });
        };
        let key = self.0.ec_key()?;
        let (mut x, mut y) = (BigNum::new()?, BigNum::new()?);
        let mut context = BigNumContext::new()?;
        key.public_key()
            .affine_coordinates(key.group(), &mut x, &mut y, &mut context)?;
        Ok(Public::Ec {
            curve,
            x: padded(&x, curve.bytes())?,
            y: padded(&y, curve.bytes())?,
        })
    }

    pub fn sign(&self, algorithm: Signature, value: &[u8]) -> Result<Vec<u8>> {
        let mut out = Vec::new();
        match algorithm {
            Signature::Ecdsa(curve) => {
                let key = self.0.ec_key()?;
                let signature = EcdsaSig::sign(value, &key)?;
                out = padded(signature.r(), curve.bytes())?;
                out.extend(padded(signature.s(), curve.bytes())?);
            }
            Signature::Pkcs1(None) => {
                let key = self.0.rsa()?;
                out.resize(key.size() as usize, 0);
                let length = key.private_encrypt(value, &mut out, Padding::PKCS1)?;
                out.truncate(length);
            }
            Signature::Pkcs1(Some(_)) | Signature::Pss(_) => {
                let mut context = PkeyCtx::new(&self.0)?;
                context.sign_init()?;
                pad_signature(&mut context, algorithm)?;
                context.sign_to_vec(value, &mut out)?;
            }
        }
        Ok(out)
    }

    /// Whether this is the signature of the value. Nothing else that is wrong
    /// with a signature is told apart.
    pub fn verify(&self, algorithm: Signature, value: &[u8], signature: &[u8]) -> Result<bool> {
        if let Signature::Ecdsa(curve) = algorithm {
            if signature.len() != 2 * curve.bytes() {
                return Ok(false);
            }
            let (r, s) = signature.split_at(curve.bytes());
            let (r, s) = (BigNum::from_slice(r)?, BigNum::from_slice(s)?);
            let signature = EcdsaSig::from_private_components(r, s)?;
            let key = self.0.ec_key()?;
            return Ok(signature.verify(value, &key).unwrap_or(false));
        }
        let key = self.0.rsa()?;
        if signature.len() != key.size() as usize {
            return Ok(false);
        }
        if let Signature::Pkcs1(None) = algorithm {
            let mut signed = vec![0; signature.len()];
            return Ok(key
                .public_decrypt(signature, &mut signed, Padding::PKCS1)
                .is_ok_and(|length| signed[..length] == *value));
        }
        let mut context = PkeyCtx::new(&self.0)?;
        context.verify_init()?;
        pad_signature(&mut context, algorithm)?;
        Ok(context.verify(value, signature).unwrap_or(false))
    }

    pub fn encrypt(&self, algorithm: Cipher, value: &[u8]) -> Result<Vec<u8>> {
        let mut out = Vec::new();
        let mut context = PkeyCtx::new(&self.0)?;
        context.encrypt_init()?;
        match algorithm {
            Cipher::Pkcs1 => context.set_rsa_padding(Padding::PKCS1)?,
            Cipher::Oaep(hash) => pad_oaep(&mut context, hash)?,
        }
        context.encrypt_to_vec(value, &mut out)?;
        Ok(out)
    }

    pub fn decrypt(&self, algorithm: Cipher, value: &[u8]) -> Result<Vec<u8>> {
        let key = self.0.rsa()?;
        let size = key.size() as usize;
        // A short block is a number with zeros at the start.
        let number = BigNum::from_slice(value)?;
        if *number >= *key.n() {
            return Err(Failed);
        }
        let block = padded(&number, size)?;
        let mut out = Vec::new();
        match algorithm {
            Cipher::Oaep(hash) if value.len() <= size => {
                let mut context = PkeyCtx::new(&self.0)?;
                context.decrypt_init()?;
                pad_oaep(&mut context, hash)?;
                context.decrypt_to_vec(&block, &mut out)?;
            }
            Cipher::Oaep(_) => return Err(Failed),
            Cipher::Pkcs1 => {
                // The library answers a wrong padding with made-up data, which
                // would look like a success here. So look at the padding.
                out.resize(size, 0);
                key.private_decrypt(&block, &mut out, Padding::NONE)?;
                out = without_padding(&out).ok_or(Failed)?.to_vec();
            }
        }
        Ok(out)
    }
}

/// The message of a block 0, 2, at least 8 other bytes that are not zero, 0,
/// message.
fn without_padding(block: &[u8]) -> Option<&[u8]> {
    let rest = block.strip_prefix(&[0, 2])?;
    let end = rest.iter().position(|&byte| byte == 0)?;
    (end >= 8).then(|| &rest[end + 1..])
}

fn pad_signature(context: &mut PkeyCtx<Private>, algorithm: Signature) -> Result<()> {
    match algorithm {
        Signature::Pss(hash) => {
            context.set_rsa_padding(Padding::PKCS1_PSS)?;
            context.set_signature_md(digest(hash))?;
            context.set_rsa_mgf1_md(digest(hash))?;
            context.set_rsa_pss_saltlen(RsaPssSaltlen::DIGEST_LENGTH)?;
        }
        Signature::Pkcs1(Some(hash)) => {
            context.set_rsa_padding(Padding::PKCS1)?;
            context.set_signature_md(digest(hash))?;
        }
        Signature::Pkcs1(None) | Signature::Ecdsa(_) => return Err(Failed),
    }
    Ok(())
}

fn pad_oaep(context: &mut PkeyCtx<Private>, hash: Hash) -> Result<()> {
    context.set_rsa_padding(Padding::PKCS1_OAEP)?;
    context.set_rsa_oaep_md(digest(hash))?;
    context.set_rsa_mgf1_md(digest(hash))?;
    Ok(())
}

/// One less than the number, which must stay above one.
fn less_one(number: &BigNumRef) -> Result<BigNum> {
    let mut out = number.to_owned()?;
    out.sub_word(1)?;
    if out.is_negative() || out.num_bits() < 2 {
        return Err(Failed);
    }
    Ok(out)
}

/// The numbers that speed up the use of a private RSA key.
fn derive(d: &BigNumRef, p: &BigNumRef, q: &BigNumRef) -> Result<[BigNum; 3]> {
    let mut context = BigNumContext::new()?;
    let (p1, q1) = (less_one(p)?, less_one(q)?);
    let mut out = [BigNum::new()?, BigNum::new()?, BigNum::new()?];
    out[0].nnmod(d, &p1, &mut context)?;
    out[1].nnmod(d, &q1, &mut context)?;
    // For a prime p this is the inverse of q. For any other number it is not,
    // and the check of the key finds that.
    let mut p2 = p1;
    p2.sub_word(1)?;
    out[2].mod_exp(q, &p2, p, &mut context)?;
    Ok(out)
}

/// A key that is not sound could give away its secret with its first signature.
fn check_rsa(
    n: &BigNumRef,
    e: &BigNumRef,
    d: &BigNumRef,
    [p, q]: [&BigNumRef; 2],
    [dp, dq, qi]: [&BigNumRef; 3],
) -> Result<()> {
    let mut context = BigNumContext::new()?;
    let mut product = BigNum::new()?;
    product.checked_mul(p, q, &mut context)?;
    let half = n.num_bits() / 2;
    let mut distance = BigNum::new()?;
    distance.checked_sub(p, q)?;
    let sound = n.is_bit_set(0)
        && e.is_bit_set(0)
        && e.num_bits() > 1
        && *product == *n
        && *d < *n
        && *qi < *p
        // Close primes can be found from their product.
        && distance.num_bits() > half - 100
        && d.num_bits() > half;
    if !sound {
        return Err(Failed);
    }
    let mut rest = BigNum::new()?;
    for (prime, part) in [(p, dp), (q, dq)] {
        let less = less_one(prime)?;
        rest.nnmod(d, &less, &mut context)?;
        if *rest != *part {
            return Err(Failed);
        }
        rest.mod_mul(part, e, &less, &mut context)?;
        if !is_one(&rest) {
            return Err(Failed);
        }
    }
    rest.mod_mul(qi, q, p, &mut context)?;
    if is_one(&rest) { Ok(()) } else { Err(Failed) }
}

fn is_one(number: &BigNumRef) -> bool {
    number.num_bits() == 1 && !number.is_negative()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_a_sound_rsa_key_is_read() {
        let made = Key::generate(Spec::Rsa(2048)).unwrap();
        let key = made.0.rsa().unwrap();
        let numbers = || RsaNumbers {
            n: key.n().to_vec(),
            e: key.e().to_vec(),
            d: key.d().to_vec(),
            p: key.p().unwrap().to_vec(),
            q: key.q().unwrap().to_vec(),
            crt: Some([key.dmp1(), key.dmq1(), key.iqmp()].map(|n| n.unwrap().to_vec())),
        };
        let stored = made.store().unwrap();
        for crt in [numbers().crt, None] {
            let read = Key::from_rsa(&RsaNumbers { crt, ..numbers() }).unwrap();
            assert_eq!(read.store().unwrap(), stored);
        }
        let flip = |number: &mut Vec<u8>| *number.last_mut().unwrap() ^= 2;
        let broken: [fn(&mut RsaNumbers) -> &mut Vec<u8>; 7] = [
            |k| &mut k.n,
            |k| &mut k.e,
            |k| &mut k.d,
            |k| &mut k.p,
            |k| &mut k.q,
            |k| &mut k.crt.as_mut().unwrap()[0],
            |k| &mut k.crt.as_mut().unwrap()[2],
        ];
        for part in broken {
            let mut key = numbers();
            flip(part(&mut key));
            assert!(Key::from_rsa(&key).is_err());
        }
    }

    #[test]
    fn a_padding_has_its_exact_form() {
        let block = |zeros: usize| [&[0, 2][..], &vec![7; zeros], &[0, 9]].concat();
        assert_eq!(without_padding(&block(8)), Some(&[9][..]));
        assert_eq!(without_padding(&block(7)), None);
        assert_eq!(without_padding(&[7; 32]), None);
        assert_eq!(without_padding(&[&[0, 2][..], &[7; 30]].concat()), None);
    }
}
