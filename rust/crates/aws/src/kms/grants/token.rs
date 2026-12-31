use super::*;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD as URL};
use hmac::{Hmac, KeyInit, Mac};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use sha2::Sha256;

pub(super) const GRANT: &str = "kmsg1";
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Grant {
    pub region: String,
    pub key: String,
    pub grant: String,
    pub nonce: String,
}

pub(super) struct Signer([u8; 32]);
impl Signer {
    pub fn load(tx: &Transaction<'_>) -> Result<Self> {
        let bytes: Vec<u8> = tx.query_row(
            "SELECT secret FROM aws_kms_grant_signer WHERE singleton=1",
            [],
            |r| r.get(0),
        )?;
        Ok(Self(bytes.try_into().map_err(|_| Error::internal())?))
    }
    fn mac(&self, payload: &str) -> Result<Hmac<Sha256>> {
        let mut mac = Hmac::<Sha256>::new_from_slice(&self.0).map_err(|_| Error::internal())?;
        mac.update(payload.as_bytes());
        Ok(mac)
    }
    pub fn seal(&self, purpose: &str, fields: &impl Serialize) -> Result<String> {
        let body = URL.encode(crate::parameters::wire::encode(fields));
        let payload = format!("{purpose}.{body}");
        let signature = URL.encode(self.mac(&payload)?.finalize().into_bytes());
        Ok(format!("{payload}.{signature}"))
    }
    pub fn open<T: DeserializeOwned>(&self, purpose: &str, value: &str) -> Option<T> {
        let (payload, signature) = value.rsplit_once('.')?;
        let (prefix, body) = payload.split_once('.')?;
        if prefix != purpose {
            return None;
        }
        let decode = |s: &str| URL.decode(s.replace(['\r', '\n'], "")).ok();
        self.mac(payload)
            .ok()?
            .verify_slice(&decode(signature)?)
            .ok()?;
        serde_json::from_slice(&decode(body)?).ok()
    }
    pub fn grant(&self, value: &str, region: &str, id: &str) -> Result<String> {
        const BAD: Error = Error("InvalidGrantTokenException", "Invalid local grant token.");
        if value.len() > 8192 {
            return Err(BAD);
        }
        let grant: Grant = self.open(GRANT, value).ok_or(BAD)?;
        if grant.region != region || grant.key != id {
            return Err(BAD);
        }
        Ok(grant.grant)
    }
}
