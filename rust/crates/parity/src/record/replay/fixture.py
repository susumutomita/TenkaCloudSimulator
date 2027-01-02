"""Offline fixture operations only. No client, network, profile or key store."""
import base64
import json
import re
import sys
from datetime import datetime, timedelta, timezone
from urllib.parse import parse_qsl, quote

from botocore.auth import S3SigV4Auth, SigV4Auth, SigV2Auth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials


def sign(args):
    # Use only the fields signed by the SDK at the time of capture. Some
    # fixtures add the simulator header after signing (notably S3).
    service = args["service"]
    request = AWSRequest(method=args["method"], url=args["url"],
                         data=base64.b64decode(args["body"]), headers=args["headers"])
    signer = S3SigV4Auth if service == "s3" else SigV4Auth
    local = (Credentials("TCSIMOPERATOR", args["local_operator"]) if service == "sts"
             else Credentials("TCSIMPARITY", "dummy-local-only"))
    signer(local, service, args["region"]).add_auth(request)
    return {key.lower(): value for key, value in request.headers.items()
            if key.lower() in ("authorization", "x-amz-date", "x-amz-content-sha256")}


def simpledb(args):
    # Restore only the two redacted values. Preserve timestamp, spacing,
    # escaping, member order and other Query bytes exactly as recorded.
    body = args["body"]
    fields = parse_qsl(body, keep_blank_values=True, strict_parsing=True, errors="strict")
    params = dict(fields)
    if (len(params) != len(fields) or params["SignatureVersion"] != "2"
            or params["SignatureMethod"] != "HmacSHA256"):
        raise ValueError("unexpected SimpleDB fixture")
    for name in ("AWSAccessKeyId", "Signature"):
        if not re.fullmatch(r"\[redacted:[a-f0-9]{64}\]", params[name]):
            raise ValueError("missing SimpleDB marker")
    credentials = Credentials("TCSIMPARITY", "dummy-local-only")
    body = body.replace("AWSAccessKeyId=" + params["AWSAccessKeyId"],
                        "AWSAccessKeyId=" + credentials.access_key)
    params["AWSAccessKeyId"] = credentials.access_key
    request = AWSRequest(method="POST", url="http://" + args["host"] + "/")
    _, signature = SigV2Auth(credentials).calc_signature(request, params)
    return body.replace("Signature=" + params["Signature"], "Signature=" + quote(signature, safe=""))


def imported():
    # Recreate the one-use pair from acm_certificates.fixture_values. The
    # recorder intentionally never has a recoverable copy of the private key.
    from cryptography import x509
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.hazmat.primitives.asymmetric import ec
    from cryptography.x509.oid import NameOID
    key = ec.generate_private_key(ec.SECP256R1())
    name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "imported.fixture.example")])
    now = datetime.now(timezone.utc)
    cert = (x509.CertificateBuilder().subject_name(name).issuer_name(name)
            .public_key(key.public_key()).serial_number(0x1234)
            .not_valid_before(now - timedelta(days=1)).not_valid_after(now + timedelta(days=36500))
            .add_extension(x509.SubjectAlternativeName([x509.DNSName("imported.fixture.example")]),
                           critical=False).sign(key, hashes.SHA256()))
    pem = serialization.Encoding.PEM
    return {"Certificate": base64.b64encode(cert.public_bytes(pem)).decode(),
            "PrivateKey": base64.b64encode(key.private_bytes(
                pem, serialization.PrivateFormat.PKCS8, serialization.NoEncryption())).decode()}


def verify(reply):
    from cryptography import x509
    from cryptography.hazmat.primitives import serialization
    leaf = x509.load_pem_x509_certificate(reply["Certificate"].encode())
    chain = [leaf]
    if reply.get("CertificateChain"):
        chain.extend(x509.load_pem_x509_certificates(reply["CertificateChain"].encode()))
    for cert, ca in zip(chain, chain[1:] + [chain[-1]]):
        cert.verify_directly_issued_by(ca)
    if "PrivateKey" in reply:
        key = serialization.load_pem_private_key(reply["PrivateKey"].encode(), b"passphrase")
        if key.public_key() != leaf.public_key():
            raise ValueError("key mismatch")
    return True


def shape(args):
    from cryptography import x509
    from cryptography.hazmat.primitives import serialization
    raw = base64.b64decode(args["data"])
    if args["csr"]:
        csr = (x509.load_pem_x509_csr(raw) if raw.startswith(b"-----")
               else x509.load_der_x509_csr(raw))
        if not csr.is_signature_valid:
            raise ValueError("CSR signature")
        return [csr.subject.rfc4514_string(), csr.public_key().key_size,
                csr.signature_algorithm_oid.dotted_string, str(csr.extensions)]
    certs = (x509.load_pem_x509_certificates(raw) if raw.startswith(b"-----")
             else [x509.load_der_x509_certificate(raw)])
    result = []
    for cert in certs:
        result.append(dict(subject=cert.subject.rfc4514_string(),
                           issuer=cert.issuer.rfc4514_string(),
                           algorithm=cert.signature_algorithm_oid.dotted_string,
                           key=type(cert.public_key()).__name__, bits=cert.public_key().key_size,
                           lifetime=int((cert.not_valid_after_utc - cert.not_valid_before_utc).total_seconds()),
                           serial=hex(cert.serial_number), before=int(cert.not_valid_before_utc.timestamp()),
                           extensions=[(ext.oid.dotted_string, ext.critical,
                                        None if isinstance(ext.value, (x509.SubjectKeyIdentifier,
                                                                       x509.AuthorityKeyIdentifier))
                                        else str(ext.value)) for ext in cert.extensions]))
    return result


def dispatch(args):
    if args["action"] == "simpledb":
        return simpledb(args)
    if args["action"] == "sign":
        return sign(args)
    if args["action"] == "import":
        return imported()
    if args["action"] == "verify":
        return verify(args["reply"])
    if args["action"] == "shape":
        return shape(args)
    raise ValueError("unknown operation")


for line in sys.stdin:
    try:
        result = dispatch(json.loads(line))
    except Exception:
        # Exception messages from SDKs can contain raw inputs.
        result = None
    print(json.dumps(result))
