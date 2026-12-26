"""Google Cloud keys and secrets through the official discovery client against two real binaries.

Other tools check the results: cryptography verifies signatures, encrypts for a
private key, and checks a chain of certificates and a revocation list. State
survives a restart, another subject and another team see nothing, and destroyed
material is in no byte of the state file. The client is google-api-python-client
with its pinned static discovery documents. No Google account or network is used.
"""
import base64
import datetime
import json
from pathlib import Path
import sqlite3
import tempfile

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, padding
from cryptography.x509 import verification
import google_crc32c
from googleapiclient.errors import HttpError

from aws_catalog import Team
from gcp_catalog_fixtures import client

PROJECT = 'projects/tenkacloud-local'


def refused(call, code, status, text=''):
    try:
        call.execute(num_retries=0)
    except HttpError as error:
        body = json.loads(error.content)['error']
        assert (error.resp.status, body['status']) == (code, status) and text in body['message'], error.content
        return
    raise AssertionError('not refused: ' + call.uri)


def do(call):
    return call.execute(num_retries=0)


def b64(data):
    return base64.b64encode(data).decode()


def raw(text):
    return base64.b64decode(text, validate=True)


def crc(data):
    return str(google_crc32c.value(data))


def outsider(team):
    """A token of another subject of the same team, which may do everything in AWS."""
    team.control('PUT', '/_simulator/v1/iam/principals/security-outsider/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
    return team.control('POST', '/_simulator/v1/access', {'Principal': 'security-outsider'})['AccessToken']


def change(team, statement, *values):
    """Edits the state file of a stopped simulator, to let time pass."""
    with sqlite3.connect(team.database) as db:
        assert db.execute(statement, values).rowcount == 1, statement


def material(team, query, *values):
    with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as db:
        found = [bytes(row[0]) for row in db.execute(query, values)]
    data = team.database.read_bytes()
    assert found and all(data.count(value) == 1 for value in found), 'the state file does not have the material that the test looks for'
    return found


def kms(team, other):
    rings = client(team, {'api': 'cloudkms.v1'}).projects().locations().keyRings()
    keys, ring = rings.cryptoKeys(), f'{PROJECT}/locations/us-east1/keyRings/app'
    versions = keys.cryptoKeyVersions()
    assert do(rings.create(parent=f'{PROJECT}/locations/us-east1', keyRingId='app', body={}))['name'] == ring

    def key(name, purpose, algorithm):
        body = {'purpose': purpose, 'versionTemplate': {'algorithm': algorithm}, 'destroyScheduledDuration': '86400s'}
        created = do(keys.create(parent=ring, cryptoKeyId=name, body=body))
        assert created['versionTemplate'] == {'protectionLevel': 'SOFTWARE', 'algorithm': algorithm}, created
        return created['name']

    data, context = b'card 4242', b'order 7'
    disk = key('disk', 'ENCRYPT_DECRYPT', 'GOOGLE_SYMMETRIC_ENCRYPTION')
    sealed = do(keys.encrypt(name=disk, body={'plaintext': b64(data), 'plaintextCrc32c': crc(data), 'additionalAuthenticatedData': b64(context)}))
    box = raw(sealed['ciphertext'])
    assert sealed['verifiedPlaintextCrc32c'] is True and sealed['ciphertextCrc32c'] == crc(box) and data not in box, sealed
    sealed = {'ciphertext': b64(box), 'ciphertextCrc32c': crc(box), 'additionalAuthenticatedData': b64(context)}
    second = do(versions.create(parent=disk, body={}))['name']
    assert do(keys.updatePrimaryVersion(name=disk, body={'cryptoKeyVersionId': '2'}))['primary']['name'] == second
    refused(keys.encrypt(name=disk, body={'plaintext': b64(data), 'plaintextCrc32c': '1'}), 400, 'INVALID_ARGUMENT', 'did not match')
    refused(keys.decrypt(name=disk, body={**sealed, 'additionalAuthenticatedData': b64(b'order 8')}), 400, 'INVALID_ARGUMENT')

    digest = hashes.Hash(hashes.SHA256())
    digest.update(data)
    digest = digest.finalize()
    for algorithm, scheme in {
            'EC_SIGN_P256_SHA256': (ec.ECDSA(hashes.SHA256()),),
            'RSA_SIGN_PSS_2048_SHA256': (padding.PSS(padding.MGF1(hashes.SHA256()), 32), hashes.SHA256()),
            'RSA_SIGN_PKCS1_2048_SHA256': (padding.PKCS1v15(), hashes.SHA256())}.items():
        name = key(algorithm, 'ASYMMETRIC_SIGN', algorithm) + '/cryptoKeyVersions/1'
        public = do(versions.getPublicKey(name=name))
        assert public['pemCrc32c'] == crc(public['pem'].encode()), public
        public = serialization.load_pem_public_key(public['pem'].encode())
        signed = do(versions.asymmetricSign(name=name, body={'digest': {'sha256': b64(digest)}, 'digestCrc32c': crc(digest)}))
        assert signed['verifiedDigestCrc32c'] is True and signed['signatureCrc32c'] == crc(raw(signed['signature'])), signed
        public.verify(raw(signed['signature']), data, *scheme)  # raises if the signature is wrong

    letter = key('letter', 'ASYMMETRIC_DECRYPT', 'RSA_DECRYPT_OAEP_2048_SHA256') + '/cryptoKeyVersions/1'
    public = serialization.load_pem_public_key(do(versions.getPublicKey(name=letter))['pem'].encode())
    closed = public.encrypt(data, padding.OAEP(padding.MGF1(hashes.SHA256()), hashes.SHA256(), None))
    assert raw(do(versions.asymmetricDecrypt(name=letter, body={'ciphertext': b64(closed)}))['plaintext']) == data

    stamp = key('stamp', 'MAC', 'HMAC_SHA256') + '/cryptoKeyVersions/1'
    tag = do(versions.macSign(name=stamp, body={'data': b64(data)}))['mac']
    for text, same in ((data, True), (b'card 4243', False)):
        checked = do(versions.macVerify(name=stamp, body={'data': b64(text), 'mac': tag}))
        assert checked['success'] is same and checked['verifiedSuccessIntegrity'] is same, checked

    refused(keys.create(parent=ring, cryptoKeyId='hsm', body={'purpose': 'ENCRYPT_DECRYPT', 'versionTemplate': {'protectionLevel': 'HSM'}}),
            400, 'INVALID_ARGUMENT', 'SOFTWARE only')
    refused(keys.create(parent=ring, cryptoKeyId='disk', body={'purpose': 'ENCRYPT_DECRYPT'}), 409, 'ALREADY_EXISTS')
    refused(keys.getIamPolicy(resource=disk), 501, 'UNIMPLEMENTED')
    stranger = client(team, {'api': 'cloudkms.v1'}, outsider(team)).projects().locations().keyRings().cryptoKeys()
    for name in (disk, ring + '/cryptoKeys/none'):  # The refusal does not tell which key exists.
        refused(stranger.decrypt(name=name, body=sealed), 403, 'PERMISSION_DENIED', 'cloudkms.cryptoKeyVersions.useToDecrypt')
    elsewhere = client(other, {'api': 'cloudkms.v1'}).projects().locations().keyRings()
    assert do(elsewhere.list(parent=f'{PROJECT}/locations/us-east1'))['totalSize'] == 0, 'another team sees the key ring'
    refused(elsewhere.cryptoKeys().decrypt(name=disk, body=sealed), 404, 'NOT_FOUND')

    first = disk + '/cryptoKeyVersions/1'
    assert do(versions.destroy(name=first, body={}))['state'] == 'DESTROY_SCHEDULED'
    refused(keys.decrypt(name=disk, body=sealed), 400, 'FAILED_PRECONDITION', 'DESTROY_SCHEDULED')
    team.stop()
    rings.close()  # Its connection has ended.
    team.start()
    assert do(versions.restore(name=first, body={}))['state'] == 'DISABLED'
    do(versions.patch(name=first, updateMask='state', body={'state': 'ENABLED'}))
    opened = do(keys.decrypt(name=disk, body=sealed))
    assert raw(opened['plaintext']) == data and opened['plaintextCrc32c'] == crc(data) and opened['usedPrimary'] is False, opened
    do(versions.destroy(name=first, body={}))
    team.stop()
    rings.close()  # Its connection has ended.
    secrets = material(team, "SELECT m.data FROM gcp_kms_material m JOIN gcp_kms_versions v ON v.seq=m.version WHERE v.state='DESTROY_SCHEDULED'")
    change(team, "UPDATE gcp_kms_versions SET destroy_at=0 WHERE state='DESTROY_SCHEDULED'")
    team.start()
    assert do(versions.get(name=first))['state'] == 'DESTROYED'
    refused(versions.restore(name=first, body={}), 400, 'FAILED_PRECONDITION')
    page = do(keys.list(parent=ring, pageSize=2))
    more = do(keys.list_next(keys.list(parent=ring, pageSize=2), page))
    assert page['totalSize'] == 6 and len(page['cryptoKeys'] + more['cryptoKeys']) == 4, page
    return secrets


def secrets(team, other):
    projects = client(team, {'api': 'secretmanager.v1'}).projects()
    everywhere, regional = projects.secrets(), projects.locations().secrets()
    name = do(everywhere.create(parent=PROJECT, secretId='db', body={
        'replication': {'automatic': {}}, 'labels': {'team': 'red'}, 'versionDestroyTtl': '86400s'}))['name']
    old, new = b'gone-password-1', b'kept-password-2'
    first = do(everywhere.addVersion(parent=name, body={'payload': {'data': b64(old), 'dataCrc32c': crc(old)}}))
    assert first['name'] == name + '/versions/1' and first['clientSpecifiedPayloadChecksum'] is True, first
    do(everywhere.addVersion(parent=name, body={'payload': {'data': b64(new)}}))
    do(everywhere.patch(name=name, updateMask='version_aliases', body={'versionAliases': {'before': '1'}}))
    for version, value in (('latest', new), ('before', old), ('1', old)):
        got = do(everywhere.versions().access(name=f'{name}/versions/{version}'))['payload']
        assert raw(got['data']) == value and got['dataCrc32c'] == crc(value), version
    refused(everywhere.addVersion(parent=name, body={'payload': {'data': b64(new), 'dataCrc32c': crc(old)}}), 400, 'INVALID_ARGUMENT')
    refused(everywhere.create(parent=PROJECT, secretId='told', body={'replication': {'automatic': {}}, 'topics': [{'name': PROJECT + '/topics/t'}]}),
            400, 'INVALID_ARGUMENT', 'topics')
    refused(everywhere.versions().enable(name=name + '/versions/1', body={'etag': '"other"'}), 400, 'FAILED_PRECONDITION', 'etag')
    refused(everywhere.getIamPolicy(resource=name), 501, 'UNIMPLEMENTED')
    near = f'{PROJECT}/locations/us-east1'
    region = do(regional.create(parent=near, secretId='db', body={}))['name']
    do(regional.addVersion(parent=region, body={'payload': {'data': b64(b'regional-3')}}))

    parameters = client(team, {'api': 'parametermanager.v1'}).projects().locations().parameters()
    text = f'user: app\npassword: __REF__("//secretmanager.googleapis.com/{name}/versions/latest")\nother: __REF__(//secretmanager.googleapis.com/{region}/versions/1)\n'
    settings = do(parameters.create(parent=near, parameterId='settings', body={'format': 'YAML'}))['name']
    do(parameters.versions().create(parent=settings, parameterVersionId='v1', body={'payload': {'data': b64(text.encode())}}))
    rendered = do(parameters.versions().render(name=settings + '/versions/v1'))
    assert raw(rendered['renderedPayload']).decode() == 'user: app\npassword: kept-password-2\nother: regional-3\n', rendered
    assert raw(rendered['payload']['data']).decode() == text, 'the stored value has changed'

    token = outsider(team)
    for path in (name, PROJECT + '/secrets/none'):  # The refusal does not tell which secret exists.
        refused(client(team, {'api': 'secretmanager.v1'}, token).projects().secrets().versions().access(name=path + '/versions/1'),
                403, 'PERMISSION_DENIED', 'secretmanager.versions.access')
    refused(client(team, {'api': 'parametermanager.v1'}, token).projects().locations().parameters().versions().render(name=settings + '/versions/v1'), 403, 'PERMISSION_DENIED')
    assert do(client(other, {'api': 'secretmanager.v1'}).projects().secrets().list(parent=PROJECT)) == {'totalSize': 0}, 'another team sees the secret'

    waiting = do(everywhere.versions().destroy(name=name + '/versions/1', body={}))
    assert waiting['state'] == 'DISABLED' and 'scheduledDestroyTime' in waiting, waiting
    team.stop()
    projects.close()  # Its connection has ended.
    gone = material(team, 'SELECT v.data FROM gcp_secret_values v JOIN gcp_secret_versions o ON o.seq=v.version WHERE o.destroy_at IS NOT NULL')
    assert gone == [old]
    change(team, 'UPDATE gcp_secret_versions SET destroy_at=0 WHERE destroy_at IS NOT NULL')
    team.start()
    assert do(everywhere.versions().get(name=name + '/versions/1'))['state'] == 'DESTROYED'
    assert raw(do(everywhere.versions().access(name=name + '/versions/latest'))['payload']['data']) == new
    refused(parameters.delete(name=settings), 400, 'FAILED_PRECONDITION', 'has versions')
    do(parameters.versions().delete(name=settings + '/versions/v1'))
    do(parameters.delete(name=settings))
    do(everywhere.delete(name=name))
    do(regional.delete(name=region))
    refused(everywhere.versions().access(name=name + '/versions/latest'), 404, 'NOT_FOUND')
    return [*gone, new, b'regional-3', b'user: app']


def authorities(team, other):
    locations = client(team, {'api': 'privateca.v1'}).projects().locations()
    pools, near = locations.caPools(), f'{PROJECT}/locations/us-east1'
    owners, issued = pools.certificateAuthorities(), pools.certificates()

    def done(call):
        operation = do(call)
        assert operation['done'] is True and do(locations.operations().get(name=operation['name'])) == operation, operation
        return operation['response']

    def authority(name, kind, length, algorithm):
        pool = done(pools.create(parent=near, caPoolId=name, body={'tier': 'ENTERPRISE', 'publishingOptions': {'publishCrl': True}}))['name']
        return pool, done(owners.create(parent=pool, certificateAuthorityId=name, body={
            'type': kind, 'keySpec': {'algorithm': algorithm}, 'lifetime': '315360000s',
            'config': {'subjectConfig': {'subject': {'commonName': name, 'organization': 'Test'}}, 'x509Config': {
                'caOptions': {'isCa': True, 'maxIssuerPathLength': length}, 'keyUsage': {'baseKeyUsage': {'certSign': True, 'crlSign': True}}}}}))

    top, root = authority('root', 'SELF_SIGNED', 1, 'RSA_PKCS1_2048_SHA256')
    pool, sub = authority('sub', 'SUBORDINATE', 0, 'EC_P256_SHA256')
    assert (root['state'], sub['state']) == ('STAGED', 'AWAITING_USER_ACTIVATION')
    done(owners.enable(name=root['name'], body={}))
    request = do(owners.fetch(name=sub['name']))['pemCsr']
    signed = do(issued.create(parent=top, certificateId='sub', body={'pemCsr': request, 'lifetime': '86400000s'}))
    assert done(owners.activate(name=sub['name'], body={
        'pemCaCertificate': signed['pemCertificate'], 'subordinateConfig': {'certificateAuthority': root['name']}}))['state'] == 'STAGED'

    key = ec.generate_private_key(ec.SECP256R1())
    names = x509.SubjectAlternativeName([x509.DNSName('shop.example.com')])
    csr = x509.CertificateSigningRequestBuilder().subject_name(x509.Name([x509.NameAttribute(x509.oid.NameOID.COMMON_NAME, 'shop')]))
    csr = csr.add_extension(names, False).sign(key, hashes.SHA256()).public_bytes(serialization.Encoding.PEM).decode()
    body = {'pemCsr': csr, 'lifetime': '864000s'}
    refused(issued.create(parent=pool, certificateId='shop', body=body), 400, 'FAILED_PRECONDITION', 'ENABLED')
    done(owners.enable(name=sub['name'], body={}))
    template = done(locations.certificateTemplates().create(parent=near, certificateTemplateId='web', body={
        'predefinedValues': {'keyUsage': {'baseKeyUsage': {'digitalSignature': True}, 'extendedKeyUsage': {'serverAuth': True}}}}))['name']
    shop = do(issued.create(parent=pool, certificateId='shop', body={**body, 'certificateTemplate': template}))
    leaf, middle, anchor = (x509.load_pem_x509_certificate(text.encode()) for text in (shop['pemCertificate'], *shop['pemCertificateChain']))
    verifier = verification.PolicyBuilder().store(verification.Store([anchor])).build_server_verifier(x509.DNSName('shop.example.com'))
    assert verifier.verify(leaf, [middle]) == [leaf, middle, anchor]  # raises if the chain is wrong
    assert leaf.public_key() == key.public_key() and leaf.not_valid_after_utc - leaf.not_valid_before_utc == datetime.timedelta(seconds=863999)
    assert shop['certificateDescription']['subjectDescription']['hexSerialNumber'] == f'{leaf.serial_number:040x}', shop
    refused(issued.create(parent=pool, certificateId='mine', body={**body, 'pemCsr': request}), 400, 'INVALID_ARGUMENT', 'maxIssuerPathLength')
    refused(pools.create(parent=near, caPoolId='x', body={'tier': 'ENTERPRISE', 'publishingOptions': {'publishCaCert': True}}), 400, 'INVALID_ARGUMENT', 'URL')
    refused(pools.getIamPolicy(resource=pool), 501, 'UNIMPLEMENTED')

    stranger = client(team, {'api': 'privateca.v1'}, outsider(team)).projects().locations().caPools()
    for name in (pool, near + '/caPools/none'):  # The refusal does not tell which pool exists.
        refused(stranger.certificates().create(parent=name, certificateId='theirs', body=body), 403, 'PERMISSION_DENIED', 'privateca.certificates.create')
    elsewhere = client(other, {'api': 'privateca.v1'}).projects().locations().caPools()
    assert do(elsewhere.list(parent=near)) == {}, 'another team sees the pool'
    refused(elsewhere.certificates().get(name=shop['name']), 404, 'NOT_FOUND')

    team.stop()
    locations.close()  # Its connection has ended.
    team.start()
    assert do(issued.get(name=shop['name'])) == shop, 'the certificate has changed'
    assert do(issued.revoke(name=shop['name'], body={'reason': 'KEY_COMPROMISE'}))['revocationDetails']['revocationState'] == 'KEY_COMPROMISE'
    lists = do(owners.certificateRevocationLists().list(parent=sub['name']))['certificateRevocationLists']
    crl = x509.load_pem_x509_crl(lists[-1]['pemCrl'].encode())
    entry = crl.get_revoked_certificate_by_serial_number(leaf.serial_number)
    assert crl.is_signature_valid(middle.public_key()) and len(crl) == 1 and lists[-1]['state'] == 'ACTIVE', lists
    assert entry.extensions.get_extension_for_class(x509.CRLReason).value.reason == x509.ReasonFlags.key_compromise
    assert lists[-1]['revokedCertificates'][0]['certificate'] == shop['name'], lists

    # One authority goes at once, the other after its grace period.
    refused(owners.delete(name=root['name']), 400, 'FAILED_PRECONDITION', 'ENABLED')
    done(owners.disable(name=root['name'], body={}))
    refused(owners.delete(name=root['name']), 400, 'FAILED_PRECONDITION', 'active certificates')
    done(owners.disable(name=sub['name'], body={}))
    assert done(owners.delete(name=sub['name']))['state'] == 'DELETED'
    team.stop()
    locations.close()  # Its connection has ended.
    keys = material(team, 'SELECT data FROM gcp_ca_keys')
    assert len(keys) == 2
    change(team, "UPDATE gcp_ca_authorities SET purge_at=0 WHERE state='DELETED'")
    team.start()
    refused(owners.undelete(name=sub['name'], body={}), 404, 'NOT_FOUND')
    done(owners.delete(name=root['name'], skipGracePeriod=True, ignoreActiveCertificates=True))
    for name in (pool, top):
        done(pools.delete(name=name))
    done(locations.certificateTemplates().delete(name=template))
    return keys


def empty(team, *tables):
    with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as db:
        for table in tables:
            assert db.execute(f'SELECT count(*) FROM {table}').fetchone()[0] == 0, table + ' keeps rows'


def run():
    with tempfile.TemporaryDirectory(prefix='tcsim-security-a-') as a, tempfile.TemporaryDirectory(prefix='tcsim-security-b-') as b:
        team, other = Team(a), Team(b)
        team.start()
        gone = []
        try:
            other.start()
            try:
                gone += kms(team, other) + secrets(team, other) + authorities(team, other)
            finally:
                other.stop()
        finally:
            team.stop()
        empty(team, 'gcp_secrets', 'gcp_secret_versions', 'gcp_secret_values', 'gcp_parameters', 'gcp_parameter_versions', 'gcp_parameter_values',
              'gcp_ca_documents', 'gcp_ca_authorities', 'gcp_ca_keys', 'gcp_ca_certificates', 'gcp_ca_crls')
        for file in Path(a).iterdir():
            data = file.read_bytes()
            assert not any(secret in data for secret in gone), f'{file.name} keeps destroyed material'
    print(json.dumps({'gcpSecurity': 'PASS', 'services': ['cloudkms.v1', 'secretmanager.v1', 'parametermanager.v1', 'privateca.v1'], 'externalCloud': False}))


if __name__ == '__main__':
    run()
