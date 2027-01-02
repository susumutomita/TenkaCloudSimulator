//! The messages that the simulator keeps. Each is declared once: as what it
//! holds and as what message::decode reads. The members that only the service
//! writes are read too, and dropped: a client may send a resource back as it
//! got it.
use crate::message::{Fields, Kind};
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use std::collections::BTreeMap;

pub(super) type Labels = BTreeMap<String, String>;

fn is_zero<T: Default + PartialEq>(value: &T) -> bool {
    *value == T::default()
}

/// The members in the first block are left out of the JSON when they are zero,
/// those after always are in it, and those after own are not kept.
macro_rules! message {
    ($(#[$doc:meta])* $name:ident {
        $($field:ident: $type:ty = $wire:literal, $kind:expr;)*
        $([always] $($kept:ident: $kept_type:ty = $kept_wire:literal, $kept_kind:expr;)*)?
        $([own] $($own:literal),*;)?
    }) => {
        $(#[$doc])*
        #[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
        #[serde(default)]
        pub(super) struct $name {
            $(#[serde(rename = $wire, skip_serializing_if = "is_zero")] pub $field: $type,)*
            $($(#[serde(rename = $kept_wire)] pub $kept: $kept_type,)*)?
        }
        impl $name {
            pub const FIELDS: Fields = &[
                $(($wire, $kind),)*
                $($(($kept_wire, $kept_kind),)*)?
                $($(($own, Kind::Any),)*)?
            ];
        }
    };
}
macro_rules! list {
    ($kind:expr) => {
        Kind::List(&$kind)
    };
    () => {
        Kind::List(&Kind::Text)
    };
}
macro_rules! object {
    ($name:ident) => {
        Kind::Object($name::FIELDS)
    };
}

/// A 64-bit integer, which protobuf JSON writes as a text.
#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub(super) struct Int64(pub i64);

impl Serialize for Int64 {
    fn serialize<S: Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        s.serialize_str(&self.0.to_string())
    }
}
impl<'de> Deserialize<'de> for Int64 {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum Either {
            Number(i64),
            Text(String),
        }
        Ok(Self(match Either::deserialize(d)? {
            Either::Number(n) => n,
            Either::Text(text) => text.parse().map_err(serde::de::Error::custom)?,
        }))
    }
}

pub(super) const TIERS: &[&str] = &["", "ENTERPRISE", "DEVOPS"];
pub(super) const PARTS: &[&str] = &[
    "KNOWN_CERTIFICATE_EXTENSION_UNSPECIFIED",
    "BASE_KEY_USAGE",
    "EXTENDED_KEY_USAGE",
    "CA_OPTIONS",
    "POLICY_IDS",
    "AIA_OCSP_SERVERS",
    "NAME_CONSTRAINTS",
];
pub(super) const ANY_CURVE: &str = "EC_SIGNATURE_ALGORITHM_UNSPECIFIED";
pub(super) const REFLECTED: &str = "REFLECTED_SPIFFE";
pub(super) const SEQUENCE: &str = "RDN_SEQUENCE";
const ATTRIBUTES: &[&str] = &[
    "ATTRIBUTE_TYPE_UNSPECIFIED",
    "COMMON_NAME",
    "COUNTRY_CODE",
    "ORGANIZATION",
    "ORGANIZATIONAL_UNIT",
    "LOCALITY",
    "PROVINCE",
    "STREET_ADDRESS",
    "POSTAL_CODE",
];
const ALGORITHMS: &[&str] = &[
    "",
    "RSA_PSS_2048_SHA256",
    "RSA_PSS_3072_SHA256",
    "RSA_PSS_4096_SHA256",
    "EC_P256_SHA256",
    "EC_P384_SHA384",
    "RSA_PKCS1_2048_SHA256",
    "RSA_PKCS1_3072_SHA256",
    "RSA_PKCS1_4096_SHA256",
];

message!(CaPool {
    tier: String = "tier", Kind::Enum("tier", TIERS);
    policy: Option<IssuancePolicy> = "issuancePolicy", object!(IssuancePolicy);
    publishing: Option<PublishingOptions> = "publishingOptions", object!(PublishingOptions);
    labels: Labels = "labels", Kind::Labels;
    [own] "name";
});
message!(PublishingOptions {
    certificate: bool = "publishCaCert", Kind::Flag;
    lists: bool = "publishCrl", Kind::Flag;
    format: String = "encodingFormat", Kind::Enum("encodingFormat", &["", "PEM", "DER"]);
});
message!(IssuancePolicy {
    key_types: Vec<AllowedKeyType> = "allowedKeyTypes", list!(object!(AllowedKeyType));
    most_lifetime: Option<String> = "maximumLifetime", Kind::Duration;
    backdate: Option<String> = "backdateDuration", Kind::Duration;
    is_start_free: bool = "allowRequesterSpecifiedNotBeforeTime", Kind::Flag;
    modes: Option<IssuanceModes> = "allowedIssuanceModes", object!(IssuanceModes);
    values: Option<X509Parameters> = "baselineValues", object!(X509Parameters);
    identity: Option<IdentityConstraints> = "identityConstraints", object!(IdentityConstraints);
    pass: Option<ExtensionConstraints> = "passthroughExtensions", object!(ExtensionConstraints);
});
message!(AllowedKeyType {
    rsa: Option<RsaKeyType> = "rsa", object!(RsaKeyType);
    curve: Option<EcKeyType> = "ellipticCurve", object!(EcKeyType);
});
message!(RsaKeyType {
    least: Int64 = "minModulusSize", Kind::Int64;
    most: Int64 = "maxModulusSize", Kind::Int64;
});
message!(EcKeyType {
    algorithm: String = "signatureAlgorithm",
        Kind::Enum("signatureAlgorithm", &[ANY_CURVE, "ECDSA_P256", "ECDSA_P384", "EDDSA_25519"]);
});
message!(IssuanceModes {
    request: bool = "allowCsrBasedIssuance", Kind::Flag;
    config: bool = "allowConfigBasedIssuance", Kind::Flag;
});
message!(IdentityConstraints {
    subject: bool = "allowSubjectPassthrough", Kind::Flag;
    other_names: bool = "allowSubjectAltNamesPassthrough", Kind::Flag;
});
message!(ExtensionConstraints {
    known: Vec<String> = "knownExtensions", list!(Kind::Enum("knownExtensions", PARTS));
    additional: Vec<ObjectId> = "additionalExtensions", list!(object!(ObjectId));
});
message!(CertificateTemplate {
    description: String = "description", Kind::Text;
    values: Option<X509Parameters> = "predefinedValues", object!(X509Parameters);
    identity: Option<IdentityConstraints> = "identityConstraints", object!(IdentityConstraints);
    pass: Option<ExtensionConstraints> = "passthroughExtensions", object!(ExtensionConstraints);
    most_lifetime: Option<String> = "maximumLifetime", Kind::Duration;
    labels: Labels = "labels", Kind::Labels;
    [own] "name", "createTime", "updateTime";
});

message!(CertificateAuthority {
    kind: String = "type", Kind::Enum("type", &["", "SELF_SIGNED", "SUBORDINATE"]);
    config: Option<CertificateConfig> = "config", object!(CertificateConfig);
    lifetime: Option<String> = "lifetime", Kind::Duration;
    subordinate: Option<SubordinateConfig> = "subordinateConfig", object!(SubordinateConfig);
    urls: Option<AccessUrls> = "userDefinedAccessUrls", object!(AccessUrls);
    labels: Labels = "labels", Kind::Labels;
    [always]
    key: KeySpec = "keySpec", object!(KeySpec);
    [own] "name", "tier", "state", "pemCaCertificates", "caCertificateDescriptions", "accessUrls",
        "createTime", "updateTime", "deleteTime", "expireTime";
});
message!(KeySpec {
    [always]
    algorithm: String = "algorithm", Kind::Enum("keySpec.algorithm", ALGORITHMS);
});
message!(SubordinateConfig {
    authority: String = "certificateAuthority", Kind::Text;
    chain: Option<IssuerChain> = "pemIssuerChain", object!(IssuerChain);
});
message!(IssuerChain {
    [always]
    certificates: Vec<String> = "pemCertificates", list!();
});
message!(AccessUrls {
    issuers: Vec<String> = "aiaIssuingCertificateUrls", list!();
    lists: Vec<String> = "crlAccessUrls", list!();
});
message!(Activation {
    certificate: String = "pemCaCertificate", Kind::Text;
    subordinate: Option<SubordinateConfig> = "subordinateConfig", object!(SubordinateConfig);
});

message!(
    /// What a caller asks a certificate for.
    Asked {
        config: Option<CertificateConfig> = "config", object!(CertificateConfig);
        request: String = "pemCsr", Kind::Text;
        template: String = "certificateTemplate", Kind::Text;
        lifetime: Option<String> = "lifetime", Kind::Duration;
        mode: String = "subjectMode", Kind::Enum("subjectMode", &["", "DEFAULT", REFLECTED, SEQUENCE]);
        not_before: Option<String> = "requestedNotBeforeTime", Kind::Time;
        labels: Labels = "labels", Kind::Labels;
        [own] "name", "issuerCertificateAuthority", "pemCertificate", "pemCertificateChain",
            "certificateDescription", "revocationDetails", "createTime", "updateTime";
    }
);

message!(
    /// A certificate without ASN.1.
    CertificateConfig {
        x509: Option<X509Parameters> = "x509Config", object!(X509Parameters);
        key: Option<PublicKey> = "publicKey", object!(PublicKey);
        [always]
        subject: SubjectConfig = "subjectConfig", object!(SubjectConfig);
    }
);
message!(SubjectConfig {
    subject: Option<Subject> = "subject", object!(Subject);
    other_names: Option<SubjectAltNames> = "subjectAltName", object!(SubjectAltNames);
});
message!(Subject {
    common_name: String = "commonName", Kind::Text;
    country: String = "countryCode", Kind::Text;
    organization: String = "organization", Kind::Text;
    unit: String = "organizationalUnit", Kind::Text;
    locality: String = "locality", Kind::Text;
    province: String = "province", Kind::Text;
    street: String = "streetAddress", Kind::Text;
    postal_code: String = "postalCode", Kind::Text;
    sequence: Vec<Names> = "rdnSequence", list!(object!(Names));
});
message!(Names {
    [always]
    attributes: Vec<Attribute> = "attributes", list!(object!(Attribute));
});
message!(Attribute {
    kind: String = "type", Kind::Enum("The type of an attribute", ATTRIBUTES);
    id: Option<ObjectId> = "objectId", object!(ObjectId);
    [always]
    value: String = "value", Kind::Text;
});
message!(SubjectAltNames {
    dns: Vec<String> = "dnsNames", list!();
    uris: Vec<String> = "uris", list!();
    emails: Vec<String> = "emailAddresses", list!();
    addresses: Vec<String> = "ipAddresses", list!();
});
message!(ObjectId {
    [always]
    path: Vec<i64> = "objectIdPath", list!(Kind::Int);
});
message!(X509Parameters {
    usage: Option<KeyUsage> = "keyUsage", object!(KeyUsage);
    authority: Option<CaOptions> = "caOptions", object!(CaOptions);
    policies: Vec<ObjectId> = "policyIds", list!(object!(ObjectId));
    ocsp: Vec<String> = "aiaOcspServers", list!();
    constraints: Option<NameConstraints> = "nameConstraints", object!(NameConstraints);
    additional: Vec<Extension> = "additionalExtensions", list!(object!(Extension));
});
message!(KeyUsage {
    base: Option<BaseKeyUsage> = "baseKeyUsage", object!(BaseKeyUsage);
    extended: Option<ExtendedKeyUsage> = "extendedKeyUsage", object!(ExtendedKeyUsage);
    unknown: Vec<ObjectId> = "unknownExtendedKeyUsages", list!(object!(ObjectId));
});
message!(BaseKeyUsage {
    digital_signature: bool = "digitalSignature", Kind::Flag;
    content_commitment: bool = "contentCommitment", Kind::Flag;
    key_encipherment: bool = "keyEncipherment", Kind::Flag;
    data_encipherment: bool = "dataEncipherment", Kind::Flag;
    key_agreement: bool = "keyAgreement", Kind::Flag;
    cert_sign: bool = "certSign", Kind::Flag;
    crl_sign: bool = "crlSign", Kind::Flag;
    encipher_only: bool = "encipherOnly", Kind::Flag;
    decipher_only: bool = "decipherOnly", Kind::Flag;
});
message!(ExtendedKeyUsage {
    server_auth: bool = "serverAuth", Kind::Flag;
    client_auth: bool = "clientAuth", Kind::Flag;
    code_signing: bool = "codeSigning", Kind::Flag;
    email_protection: bool = "emailProtection", Kind::Flag;
    time_stamping: bool = "timeStamping", Kind::Flag;
    ocsp_signing: bool = "ocspSigning", Kind::Flag;
});
message!(CaOptions {
    is_ca: Option<bool> = "isCa", Kind::Flag;
    length: Option<i64> = "maxIssuerPathLength", Kind::Int;
});
message!(NameConstraints {
    critical: bool = "critical", Kind::Flag;
    permitted_dns: Vec<String> = "permittedDnsNames", list!();
    excluded_dns: Vec<String> = "excludedDnsNames", list!();
    permitted_ips: Vec<String> = "permittedIpRanges", list!();
    excluded_ips: Vec<String> = "excludedIpRanges", list!();
    permitted_emails: Vec<String> = "permittedEmailAddresses", list!();
    excluded_emails: Vec<String> = "excludedEmailAddresses", list!();
    permitted_uris: Vec<String> = "permittedUris", list!();
    excluded_uris: Vec<String> = "excludedUris", list!();
});
message!(Extension {
    critical: bool = "critical", Kind::Flag;
    [always]
    id: ObjectId = "objectId", object!(ObjectId);
    value: String = "value", Kind::Bytes;
});
message!(PublicKey {
    [always]
    format: String = "format", Kind::Enum("publicKey.format", &["KEY_FORMAT_UNSPECIFIED", "PEM"]);
    key: String = "key", Kind::Bytes;
});

/// The seconds and nanoseconds of a duration that decode has read.
pub(super) fn nanos(duration: &str) -> i128 {
    crate::message::nanos(duration).map_or(0, i128::from)
}
