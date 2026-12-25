"""Binary Authorization and its attestations through the official discovery client.

cryptography signs, the simulator verifies: a signature with another key, for
another digest or over another payload must not count. Policies and attestations
survive a restart, another subject and another team see nothing. The client is
google-api-python-client with its pinned static discovery documents, against two
real binaries. No Google account or network is used.
"""
import base64
import hashlib
import json
import sqlite3
import tempfile

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, padding, rsa
from googleapiclient.errors import HttpError

from aws_catalog import Team
from gcp_catalog_fixtures import client

PROJECT = 'projects/tenkacloud-local'
IMAGE = 'us-docker.pkg.dev/my-project/apps/web'
DIGEST, OTHER = ('sha256:' + hashlib.sha256(name).hexdigest() for name in (b'image', b'other'))


def do(call):
    return call.execute(num_retries=0)


def refused(call, code, status, text=''):
    try:
        do(call)
    except HttpError as error:
        body = json.loads(error.content)['error']
        assert (error.resp.status, body['status']) == (code, status) and text in body['message'], error.content
        return
    raise AssertionError('not refused: ' + call.uri)


def outsider(team):
    """A token of another subject of the same team, which may do everything in AWS."""
    team.control('PUT', '/_simulator/v1/iam/principals/binauthz-outsider/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
    return team.control('POST', '/_simulator/v1/access', {'Principal': 'binauthz-outsider'})['AccessToken']


def pem(key):
    return key.public_key().public_bytes(serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo).decode()


def payload(digest):
    return json.dumps({'critical': {'identity': {'docker-reference': IMAGE}, 'image': {'docker-manifest-digest': digest},
                                    'type': 'Google cloud binauthz container signature'}}).encode()


def attestation(key_id, signed, signature):
    return {'serializedPayload': base64.b64encode(signed).decode(),
            'signatures': [{'publicKeyId': key_id, 'signature': base64.b64encode(signature).decode()}]}


def pod(digest):
    return {'apiVersion': 'v1', 'kind': 'Pod', 'metadata': {'name': 'web'}, 'spec': {'containers': [{'name': 'web', 'image': f'{IMAGE}@{digest}'}]}}


def attestors(images, analysis, key):
    """Returns the ID of the key."""
    note = PROJECT + '/notes/qa'
    do(analysis.projects().notes().create(parent=PROJECT, noteId='qa', body={'attestation': {'hint': {'humanReadableName': 'QA'}}}))
    pss = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    owned = {'noteReference': note, 'publicKeys': [{'pkixPublicKey': {'publicKeyPem': pem(key), 'signatureAlgorithm': 'ECDSA_P256_SHA256'}},
                                                   {'id': 'https://example.com/pss', 'pkixPublicKey': {'publicKeyPem': pem(pss), 'signatureAlgorithm': 'RSA_PSS_2048_SHA256'}}]}
    made = do(images.projects().attestors().create(parent=PROJECT, attestorId='qa', body={'userOwnedGrafeasNote': owned}))
    der = key.public_key().public_bytes(serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)
    key_id = 'ni:///sha-256;' + base64.urlsafe_b64encode(hashlib.sha256(der).digest()).decode().rstrip('=')
    assert made['userOwnedGrafeasNote']['publicKeys'][0]['id'] == key_id, made

    def result(given, uri):
        body = {'attestation': given, 'occurrenceNote': note, 'occurrenceResourceUri': uri}
        return do(images.projects().attestors().validateAttestationOccurrence(attestor=made['name'], body=body))
    signature = key.sign(payload(DIGEST), ec.ECDSA(hashes.SHA256()))
    salted = pss.sign(payload(DIGEST), padding.PSS(padding.MGF1(hashes.SHA256()), 32), hashes.SHA256())
    for good in (attestation(key_id, payload(DIGEST), signature), attestation('https://example.com/pss', payload(DIGEST), salted)):
        assert result(good, f'https://{IMAGE}@{DIGEST}') == {'result': 'VERIFIED'}
        denied = result(good, f'https://{IMAGE}@{OTHER}')
        assert denied['result'] == 'ATTESTATION_NOT_VERIFIABLE' and 'digest' in denied['denialReason'], denied
    for bad in (attestation(key_id, payload(OTHER), signature), attestation('https://example.com/pss', payload(OTHER), signature)):
        assert result(bad, f'{IMAGE}@{OTHER}')['result'] == 'ATTESTATION_NOT_VERIFIABLE'
    return key_id


def policy(images):
    found = do(images.projects().getPolicy(name=PROJECT + '/policy'))
    assert found['defaultAdmissionRule']['evaluationMode'] == 'ALWAYS_ALLOW', found
    rule = {'evaluationMode': 'REQUIRE_ATTESTATION', 'enforcementMode': 'ENFORCED_BLOCK_AND_AUDIT_LOG', 'requireAttestationsBy': [PROJECT + '/attestors/none']}
    found.update(clusterAdmissionRules={'us-central1-a.prod': rule}, admissionWhitelistPatterns=[{'namePattern': 'us-docker.pkg.dev/my-project/**'}])
    refused(images.projects().updatePolicy(name=found['name'], body=found), 400, 'INVALID_ARGUMENT', 'does not exist')
    rule['requireAttestationsBy'] = [PROJECT + '/attestors/qa']
    stored = do(images.projects().updatePolicy(name=found['name'], body=found))
    assert stored['clusterAdmissionRules'] == {'us-central1-a.prod': rule}, stored
    refused(images.projects().updatePolicy(name=found['name'], body={**stored, 'etag': 'old'}), 409, 'ABORTED')
    refused(images.systempolicy().getPolicy(name='locations/global/policy'), 501, 'UNIMPLEMENTED')


def evaluate(team, images, analysis, key, key_id):
    policies = images.projects().platforms().policies()
    checks = [{'displayName': 'signed', 'simpleSigningAttestationCheck': {'containerAnalysisAttestationProjects': [PROJECT], 'attestationAuthenticators': [
        {'pkixPublicKeySet': {'pkixPublicKeys': [{'publicKeyPem': pem(key), 'signatureAlgorithm': 'ECDSA_P256_SHA256'}]}}]}},
        {'displayName': 'place', 'trustedDirectoryCheck': {'trustedDirPatterns': ['*-docker.pkg.dev/my-project/*']}}]
    made = do(policies.create(parent=PROJECT + '/platforms/gke', policyId='signed', body={'gkePolicy': {'checkSets': [{'checks': checks}]}}))
    refused(policies.create(parent=PROJECT + '/platforms/gke', policyId='fresh', body={'gkePolicy': {'checkSets': [{'checks': [{'imageFreshnessCheck': {'maxUploadAgeDays': 30}}]}]}}), 400, 'INVALID_ARGUMENT', 'imageFreshnessCheck')

    def verdict(digest):
        reply = do(images.projects().platforms().gke().policies().evaluate(name=made['name'], body={'resource': pod(digest)}))
        results = reply['results'][0]['imageResults'][0]['checkSetResult']['checkResults']['results']
        assert reply['verdict'] == reply['results'][0]['verdict'] and results[1]['evaluationResult']['verdict'] == 'CONFORMANT', reply
        return reply['verdict']

    def attest(signer, digest, signed):
        body = {'resourceUri': f'https://{IMAGE}@{digest}', 'noteName': PROJECT + '/notes/qa', 'attestation': attestation(key_id, signed, signer.sign(signed, ec.ECDSA(hashes.SHA256())))}
        return do(analysis.projects().occurrences().create(parent=PROJECT, body=body))['name']
    assert verdict(DIGEST) == 'NON_CONFORMANT'
    attest(ec.generate_private_key(ec.SECP256R1()), DIGEST, payload(DIGEST))  # the key of someone else
    attest(key, OTHER, payload(DIGEST))  # stored for an image that was not signed
    assert (verdict(DIGEST), verdict(OTHER)) == ('NON_CONFORMANT', 'NON_CONFORMANT')
    good = attest(key, DIGEST, payload(DIGEST))
    assert (verdict(DIGEST), verdict(OTHER)) == ('CONFORMANT', 'NON_CONFORMANT')
    url = f'https://{IMAGE}@{DIGEST}'
    assert len(do(analysis.projects().occurrences().list(parent=PROJECT, filter=f'kind="ATTESTATION" AND resourceUrl="{url}"'))['occurrences']) == 2
    refused(analysis.projects().occurrences().list(parent=PROJECT, filter='kind="VULNERABILITY"'), 400, 'INVALID_ARGUMENT')
    images.close()  # the connections of the first process
    analysis.close()
    team.stop()
    team.start()
    assert verdict(DIGEST) == 'CONFORMANT', 'the attestation is gone after a restart'
    do(analysis.projects().occurrences().delete(name=good))
    assert verdict(DIGEST) == 'NON_CONFORMANT'
    refused(analysis.projects().occurrences().get(name=good), 404, 'NOT_FOUND')


def others(team, other):
    stranger = outsider(team)
    refused(client(team, {'api': 'binaryauthorization.v1'}, stranger).projects().getPolicy(name=PROJECT + '/policy'), 403, 'PERMISSION_DENIED', 'binaryauthorization.policy.get')
    refused(client(team, {'api': 'containeranalysis.v1'}, stranger).projects().occurrences().list(parent=PROJECT), 403, 'PERMISSION_DENIED')
    images, analysis = client(other, {'api': 'binaryauthorization.v1'}), client(other, {'api': 'containeranalysis.v1'})
    assert 'clusterAdmissionRules' not in do(images.projects().getPolicy(name=PROJECT + '/policy'))
    assert do(images.projects().attestors().list(parent=PROJECT)) == {} == do(analysis.projects().notes().list(parent=PROJECT)), 'another team sees the resources'


def clean(team, images, analysis):
    do(images.projects().platforms().policies().delete(name=PROJECT + '/platforms/gke/policies/signed'))
    do(images.projects().attestors().delete(name=PROJECT + '/attestors/qa'))
    for one in do(analysis.projects().notes().occurrences().list(name=PROJECT + '/notes/qa'))['occurrences']:
        do(analysis.projects().occurrences().delete(name=one['name']))
    do(analysis.projects().notes().delete(name=PROJECT + '/notes/qa'))


def run():
    with tempfile.TemporaryDirectory(prefix='tcsim-binauthz-a-') as a, tempfile.TemporaryDirectory(prefix='tcsim-binauthz-b-') as b:
        team, other = Team(a), Team(b)
        team.start()
        try:
            other.start()
            try:
                images, analysis = client(team, {'api': 'binaryauthorization.v1'}), client(team, {'api': 'containeranalysis.v1'})
                key = ec.generate_private_key(ec.SECP256R1())
                key_id = attestors(images, analysis, key)
                policy(images)
                evaluate(team, images, analysis, key, key_id)
                others(team, other)
                clean(team, images, analysis)
            finally:
                other.stop()
        finally:
            team.stop()
        with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as db:
            assert db.execute('SELECT kind, count(*) FROM gcp_binauthz_resources GROUP BY kind').fetchall() == [('policy', 1)]
    print(json.dumps({'gcpBinaryAuthorization': 'PASS', 'services': ['binaryauthorization.v1', 'containeranalysis.v1'], 'externalCloud': False}))


if __name__ == '__main__':
    run()
