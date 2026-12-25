"""Azure Key Vault through the official azure-keyvault-secrets and azure-keyvault-keys clients.

Every served operation is called on the built simulator: the normal use, the
refusals, a restart, a second team, and the deletion of a vault. What the vault
signs and encrypts is checked with the public key, outside of the simulator.
"""
from base64 import urlsafe_b64decode, urlsafe_b64encode
from contextlib import closing
from hashlib import sha256
import os
import signal
import sqlite3
import time
from urllib.parse import urlsplit

from azure.core.credentials import AccessToken
from azure.core.pipeline.transport import RequestsTransport
from azure.core.rest import HttpRequest
from azure.keyvault.keys import JsonWebKey, KeyClient
from azure.keyvault.keys.crypto import CryptographyClient, EncryptionAlgorithm, KeyWrapAlgorithm, SignatureAlgorithm
from azure.keyvault.secrets import SecretClient
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import ec, padding, rsa
from cryptography.hazmat.primitives.asymmetric.utils import encode_dss_signature
import requests
from requests.adapters import HTTPAdapter

from azure_catalog_fixtures import TENANT, client as management
from azure_data import GROUP, outsider, refused, teams

VAULT = 'vault-1'
DIGEST = sha256(b'message').digest()
CANARY = 'dummy-canary-value'


class NoSignIn:
    """The simulator does not read the token, so no identity service is asked."""

    def get_token(self, *scopes, **options):
        assert scopes == ('https://vault.azure.net/.default',) and options['tenant_id'] == TENANT, (scopes, options)
        return AccessToken('public-fixture-not-a-token', int(time.time()) + 3600)


class Simulator(HTTPAdapter):
    """Sends https://<vault>.vault.azure.net/... to the simulator of the team."""

    def __init__(self, team):
        super().__init__()
        self.base = team.endpoint + '/_simulator/providers/azure-keyvault'

    def send(self, request, **options):
        target = urlsplit(request.url)
        vault, _, zone = target.hostname.partition('.')
        assert zone == 'vault.azure.net', 'the client left its simulator'
        request.url = f'{self.base}/{vault}{target.path}?{target.query}'
        return super().send(request, **options)


def connect(kind, team, target=VAULT, token=None, **options):
    session = requests.Session()
    session.trust_env = False
    session.adapters.clear()
    session.mount('https://', Simulator(team))
    if token != '':
        session.headers['X-Simulator-Token'] = token or team.token
    if kind is not CryptographyClient:
        target = f'https://{target}.vault.azure.net'
    return kind(target, NoSignIn(), transport=RequestsTransport(session=session, use_env_settings=False), retry_total=0, **options)


def b64(data):
    return urlsafe_b64encode(data).decode().rstrip('=')


def secrets(team):
    c = connect(SecretClient, team)
    refused(404, c.get_secret, 'password')
    first = c.set_secret('password', CANARY, content_type='text/plain', tags={'env': 'test'})
    assert (first.value, first.properties.content_type, first.properties.tags, first.properties.enabled) == (CANARY, 'text/plain', {'env': 'test'}, True)
    assert (first.properties.recovery_level, first.properties.recoverable_days) == ('Recoverable+Purgeable', 90)
    second = c.set_secret('password', 'second')
    assert first.id != second.id and first.id.startswith('https://vault-1.vault.azure.net/secrets/password/')
    assert (c.get_secret('password').value, c.get_secret('password', first.properties.version).value) == ('second', CANARY)
    assert connect(SecretClient, team, api_version='7.6').get_secret('password').value == 'second'
    changed = c.update_secret_properties('password', first.properties.version, enabled=False, tags={})
    assert (changed.enabled, changed.content_type, changed.tags or {}) == (False, 'text/plain', {})
    refused(403, c.get_secret, 'password', first.properties.version)
    assert [p.version for p in c.list_properties_of_secret_versions('password')] == [first.properties.version, second.properties.version]
    refused(400, c.set_secret, 'large', 'v' * (25 * 1024 + 1))
    refused(501, c.backup_secret, 'password')
    for number in range(30):
        c.set_secret(f'page-{number:02}', 'dummy')
    pages = [[p.name for p in page] for page in c.list_properties_of_secrets().by_page()]
    names = [name for page in pages for name in page]
    assert [len(page) for page in pages] == [25, 6] and names.index('password') == 0 and names.index('page-29') == 30

    deletion = c.begin_delete_secret('password', _polling_interval=0)
    deletion.wait()
    gone = deletion.result()
    assert (gone.scheduled_purge_date - gone.deleted_date).days == 90 and gone.recovery_id.endswith('/deletedsecrets/password')
    refused(404, c.get_secret, 'password')
    refused(409, c.set_secret, 'password', 'third')
    assert [d.name for d in c.list_deleted_secrets()] == ['password'] and c.get_deleted_secret('password').name == 'password'
    recovery = c.begin_recover_deleted_secret('password', _polling_interval=0)
    recovery.wait()
    assert c.get_secret('password').value == 'second'
    c.begin_delete_secret('page-00', _polling_interval=0).wait()
    c.purge_deleted_secret('page-00')
    refused(404, c.get_deleted_secret, 'page-00')


def keys(team):
    c = connect(KeyClient, team)
    key = c.create_rsa_key('signer', size=2048, tags={'use': 'test'})
    assert key.key_type == 'RSA' and key.key.d is None and c.get_key('signer').key.d is None
    crypto = connect(CryptographyClient, team, key.id)
    signed = crypto.sign(SignatureAlgorithm.rs256, DIGEST).signature
    public = rsa.RSAPublicNumbers(int.from_bytes(key.key.e, 'big'), int.from_bytes(key.key.n, 'big')).public_key()
    public.verify(signed, b'message', padding.PKCS1v15(), hashes.SHA256())
    public.verify(crypto.sign(SignatureAlgorithm.ps256, DIGEST).signature, b'message', padding.PSS(padding.MGF1(hashes.SHA256()), 32), hashes.SHA256())
    assert crypto.verify(SignatureAlgorithm.rs256, DIGEST, signed).is_valid
    sealed = crypto.encrypt(EncryptionAlgorithm.rsa_oaep_256, b'data').ciphertext
    assert crypto.decrypt(EncryptionAlgorithm.rsa_oaep_256, sealed).plaintext == b'data'
    wrapped = crypto.wrap_key(KeyWrapAlgorithm.rsa_oaep, b'k' * 32).encrypted_key
    assert crypto.unwrap_key(KeyWrapAlgorithm.rsa_oaep, wrapped).key == b'k' * 32

    # The client does the operations with a public key itself. Ask the service.
    def remote(operation, **body):
        response = c.send_request(HttpRequest('POST', f'keys/signer/{key.properties.version}/{operation}', json=body))
        response.raise_for_status()
        return response.json()['value']

    assert remote('verify', alg='RS256', digest=b64(DIGEST), value=b64(signed)) is True
    assert remote('verify', alg='RS256', digest=b64(DIGEST[::-1]), value=b64(signed)) is False
    for operation, inverse in (('encrypt', 'decrypt'), ('wrapkey', 'unwrapkey')):
        text = remote(inverse, alg='RSA-OAEP', value=remote(operation, alg='RSA-OAEP', value=b64(b'data')))
        assert urlsafe_b64decode(text + '==') == b'data'

    curve = connect(CryptographyClient, team, c.create_ec_key('curve', curve='P-384').id)
    raw = curve.sign(SignatureAlgorithm.es384, b'd' * 48).signature
    assert len(raw) == 96 and curve.verify(SignatureAlgorithm.es384, b'd' * 48, raw).is_valid

    # An imported key is the same key inside and outside.
    own = ec.generate_private_key(ec.SECP256R1())
    numbers = own.private_numbers()
    size = {name: value.to_bytes(32, 'big') for name, value in
            {'d': numbers.private_value, 'x': numbers.public_numbers.x, 'y': numbers.public_numbers.y}.items()}
    imported = c.import_key('imported', JsonWebKey(kty='EC', crv='P-256', key_ops=['sign', 'verify'], **size))
    assert imported.key.x == size['x'] and imported.key.d is None
    raw = connect(CryptographyClient, team, imported.id).sign(SignatureAlgorithm.es256, DIGEST).signature
    own.public_key().verify(encode_dss_signature(int.from_bytes(raw[:32], 'big'), int.from_bytes(raw[32:], 'big')), b'message', ec.ECDSA(hashes.SHA256()))

    rotated = c.rotate_key('signer')
    assert rotated.key.n != key.key.n and rotated.properties.tags == {'use': 'test'}
    assert [p.version for p in c.list_properties_of_key_versions('signer')] == [key.properties.version, rotated.properties.version]
    assert crypto.decrypt(EncryptionAlgorithm.rsa_oaep_256, sealed).plaintext == b'data', 'the old version still decrypts'
    c.update_key_properties('signer', key.properties.version, enabled=False)
    refused(403, crypto.decrypt, EncryptionAlgorithm.rsa_oaep_256, sealed)
    c.update_key_properties('signer', key.properties.version, enabled=True, key_operations=['decrypt'])
    refused(403, crypto.sign, SignatureAlgorithm.rs256, DIGEST)
    assert sorted(p.name for p in c.list_properties_of_keys()) == ['curve', 'imported', 'signer']

    refused(400, c.create_rsa_key, 'other', hardware_protected=True)
    refused(400, c.create_ec_key, 'other', curve='P-256K')
    refused(501, c.get_key_rotation_policy, 'signer')
    refused(501, c.backup_key, 'signer')
    refused(501, c.get_random_bytes, 8)

    c.begin_delete_key('curve', _polling_interval=0).wait()
    refused(404, c.get_key, 'curve')
    assert [d.name for d in c.list_deleted_keys()] == ['curve'] and c.get_deleted_key('curve').recovery_id
    c.begin_recover_deleted_key('curve', _polling_interval=0).wait()
    assert c.get_key('curve').key_type == 'EC'
    c.begin_delete_key('curve', _polling_interval=0).wait()
    c.purge_deleted_key('curve')
    refused(404, c.get_deleted_key, 'curve')
    return key, sealed


def stop(team):
    """Stop the simulator. Its log must not hold the value of a secret."""
    process, team.process = team.process, None
    process.send_signal(signal.SIGTERM)
    _, log = process.communicate(timeout=10)
    assert process.returncode == 0 and CANARY.encode() not in log


def main():
    with teams() as (a, b):
        vaults = management(a, 'keyvault').vaults
        body = {'location': 'eastus', 'properties': {'tenantId': TENANT, 'sku': {'family': 'A', 'name': 'standard'}, 'accessPolicies': []}}
        refused(404, connect(SecretClient, a).get_secret, 'password')
        assert vaults.begin_create_or_update(GROUP, VAULT, body).result().properties.vault_uri == f'https://{VAULT}.vault.azure.net/'
        secrets(a)
        key, sealed = keys(a)
        for token, status in ((outsider(a), 403), ('', 401), (b.token, 401)):
            refused(status, connect(SecretClient, a, token=token).get_secret, 'password')
            refused(status, connect(SecretClient, a, token=token).set_secret, 'password', 'other')
            refused(status, connect(KeyClient, a, token=token).create_ec_key, 'other')
        management(b, 'keyvault').vaults.begin_create_or_update(GROUP, VAULT, body).result()
        assert not list(connect(SecretClient, b).list_properties_of_secrets()) and not list(connect(KeyClient, b).list_properties_of_keys()), \
            'a team sees the content of another team'

        protected = {**body, 'properties': {**body['properties'], 'enablePurgeProtection': True, 'softDeleteRetentionInDays': 7}}
        vaults.begin_create_or_update(GROUP, 'vault-2', protected).result()
        kept = connect(SecretClient, a, 'vault-2')
        assert kept.set_secret('password', 'dummy').properties.recovery_level == 'CustomizedRecoverable'
        kept.begin_delete_secret('password', _polling_interval=0).wait()
        refused(403, kept.purge_deleted_secret, 'password')

        stop(a)
        assert os.stat(a.database).st_mode & 0o077 == 0, 'others can read the state file'
        a.start()
        assert connect(SecretClient, a).get_secret('password').value == 'second'
        assert connect(CryptographyClient, a, key.id).decrypt(EncryptionAlgorithm.rsa_oaep_256, sealed).plaintext == b'data'
        assert connect(SecretClient, a, 'vault-2').get_deleted_secret('password').name == 'password'

        for closed, inner in (({'publicNetworkAccess': 'Disabled'}, 'ForbiddenByConnection'), ({'networkAcls': {'defaultAction': 'Deny'}}, 'ForbiddenByFirewall')):
            vaults.begin_create_or_update(GROUP, 'vault-3', {**body, 'properties': {**body['properties'], **closed}}).result()
            assert inner in str(refused(403, connect(SecretClient, a, 'vault-3').set_secret, 'password', 'dummy').error.innererror)
        for name in (VAULT, 'vault-2'):
            vaults.delete(GROUP, name)
            refused(404, connect(SecretClient, a, name).get_secret, 'password')
        vaults.begin_create_or_update(GROUP, VAULT, body).result()
        assert not list(connect(SecretClient, a).list_properties_of_secrets()) and not list(connect(SecretClient, a).list_deleted_secrets())
        assert not list(connect(KeyClient, a).list_properties_of_keys())
        stop(a)
        with closing(sqlite3.connect(a.database)) as state:
            assert state.execute('SELECT (SELECT count(*) FROM azure_keyvault_objects)+(SELECT count(*) FROM azure_keyvault_versions)').fetchone() == (0,)
    print('Key Vault passed: secrets, versions, keys, cryptography, soft delete, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
