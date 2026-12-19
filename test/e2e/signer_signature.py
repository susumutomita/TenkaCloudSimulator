"""Sign a payload with a local Signer profile, verify the signature offline, revoke it and restart.

Drives the built binary with boto3 only. The signature is verified with the
certificate carried in the returned envelope, using the `cryptography` package.
Run by hand (not part of CI): SIMULATOR_BINARY=dist/tenkacloud-simulator python3 -B test/e2e/signer_signature.py
"""
import base64
import json
import tempfile
import time

from botocore.config import Config
from cryptography import x509
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.asymmetric.utils import encode_dss_signature

from aws_catalog import Team, call, refused

FORMAT = 'application/vnd.cncf.notary.payload.v1+json'
PLATFORM = 'Notation-OCI-SHA384-ECDSA'


def b64url(text):
    return base64.urlsafe_b64decode(text + '=' * (-len(text) % 4))


def verify(blob, payload):
    """Verify a returned envelope; return the protected header and its certificate."""
    envelope = json.loads(blob)
    assert b64url(envelope['payload']) == payload
    certificate = x509.load_der_x509_certificate(base64.b64decode(envelope['header']['x5c'][0]))
    raw = b64url(envelope['signature'])
    assert len(raw) == 96
    signature = encode_dss_signature(int.from_bytes(raw[:48], 'big'), int.from_bytes(raw[48:], 'big'))
    certificate.public_key().verify(signature, (envelope['protected'] + '.' + envelope['payload']).encode(), ec.ECDSA(hashes.SHA384()))
    return json.loads(b64url(envelope['protected'])), certificate


def main():
    payload = json.dumps({'targetArtifact': {'mediaType': 'application/vnd.oci.image.manifest.v1+json', 'digest': 'sha256:' + '0' * 64, 'size': 7}}).encode()
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            signer = team.client('signer', config=Config(inject_host_prefix=False))
            profile = call(signer, 'put_signing_profile', profileName='release_notation', platformId=PLATFORM)
            signed = call(signer, 'sign_payload', profileName='release_notation', payload=payload, payloadFormat=FORMAT)
            protected, certificate = verify(signed['signature'], payload)
            assert protected['alg'] == 'ES384' and protected['cty'] == FORMAT
            assert signed['jobOwner'] == '000000000000'
            job = call(signer, 'describe_signing_job', jobId=signed['jobId'])
            assert job['status'] == 'Succeeded' and job['profileVersion'] == profile['profileVersion'] and 'revocationRecord' not in job
            # An envelope whose payload was changed does not verify under the same certificate.
            envelope = json.loads(signed['signature'])
            envelope['payload'] = base64.urlsafe_b64encode(payload + b' ').rstrip(b'=').decode()
            try:
                verify(json.dumps(envelope), payload + b' ')
            except InvalidSignature:
                pass
            else:
                raise AssertionError('a modified envelope verified')
            refused('ValidationException', lambda: signer.sign_payload(profileName='release_notation', payload=payload, payloadFormat='text/plain'), 400)
            refused('ResourceNotFoundException', lambda: signer.sign_payload(profileName='missing_profile', payload=payload, payloadFormat=FORMAT), 404)

            call(signer, 'revoke_signature', jobId=signed['jobId'], reason='release withdrawn')
            assert call(signer, 'describe_signing_job', jobId=signed['jobId'])['revocationRecord']['reason'] == 'release withdrawn'
            arn = f"arn:aws:signer:us-east-1:000000000000:/signing-jobs/{signed['jobId']}"
            status = call(signer, 'get_revocation_status', platformId=PLATFORM, signatureTimestamp=int(time.time()),
                          profileVersionArn=profile['profileVersionArn'], jobArn=arn, certificateHashes=['a'])
            assert status['revokedEntities'] == [arn]

            team.stop()
            team.start()
            signer = team.client('signer', config=Config(inject_host_prefix=False))
            assert call(signer, 'describe_signing_job', jobId=signed['jobId'])['revocationRecord']['reason'] == 'release withdrawn'
            again = call(signer, 'sign_payload', profileName='release_notation', payload=payload, payloadFormat=FORMAT)
            _, certificate2 = verify(again['signature'], payload)
            assert certificate2 == certificate, 'the profile key must survive a restart'

            call(signer, 'revoke_signing_profile', profileName='release_notation', profileVersion=profile['profileVersion'],
                 reason='key rotation', effectiveTime=int(time.time()) - 60)
            status = call(signer, 'get_revocation_status', platformId=PLATFORM, signatureTimestamp=int(time.time()),
                          profileVersionArn=profile['profileVersionArn'], jobArn=arn, certificateHashes=['a'])
            assert status['revokedEntities'] == [profile['profileVersionArn'], arn]
            refused('ValidationException', lambda: signer.sign_payload(profileName='release_notation', payload=payload, payloadFormat=FORMAT), 400)
            assert len(call(signer, 'list_signing_jobs', isRevoked=True)['jobs']) == 1
            refused('UnknownOperationException', lambda: signer.list_signing_platforms(), 501)
        finally:
            if team.process:
                team.stop()
    print('Signer: profile, SignPayload, offline verification, revocation, restart and unbound refusals passed.')


if __name__ == '__main__':
    main()
