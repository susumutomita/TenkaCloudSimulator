"""Universal Ledger through the real binary and Google's own Python client.

Needs google-cloud-universalledger==0.1.2 and cryptography besides
scripts/requirements-test.txt. Install them into an environment of their own,
because they need a newer google-api-core than the pinned one. The keys are made
here. No Google account or network is used.

    SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/gcp_universal_ledger.py
"""
import hashlib
import importlib.metadata
import os
from pathlib import Path
import subprocess
import tempfile
import time
from urllib.parse import urlsplit

try:
    from google.cloud import universalledger_v1 as ledger
    from google.cloud.universalledger_v1.services.universal_ledger.transports.rest import UniversalLedgerRestTransport
except ImportError as error:
    raise SystemExit('FAILED: google-cloud-universalledger==0.1.2 is not installed') from error
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from google.api_core import exceptions
from google.auth.credentials import AnonymousCredentials

from gcp_dns_sdk import LocalTeam

PREFIX = '/_simulator/providers/gcp/universalledger'
BINARY = Path(os.environ['SIMULATOR_BINARY']).resolve(strict=True)
P256 = ledger.KeyFormat.KEY_FORMAT_PEM_EC_P256_SHA256
OUTSIDER = 'dns-sdk-outsider'


class Party:
    def __init__(self, account_id=None):
        self.id, self.sequence = account_id, 0
        self.key = ec.generate_private_key(ec.SECP256R1())
        self.pem = self.key.public_key().public_bytes(serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo)

    def sign(self, data):
        return self.key.sign(data, ec.ECDSA(hashes.SHA256()))


def client(team, token=None):
    class Local(AnonymousCredentials):
        def before_request(self, session, method, url, headers):
            target = urlsplit(url)
            assert target.scheme == 'http' and target.netloc == f'127.0.0.1:{team.port}', 'the client left the simulator'
            headers['X-Simulator-Token'] = token or team.token
    transport = UniversalLedgerRestTransport(host=team.endpoint + PREFIX, credentials=Local())
    transport._session.trust_env = False
    return ledger.UniversalLedgerClient(transport=transport)


def serialize(value):
    return type(value).serialize(value)


def signed(sender, others=(), sequence=None, units=(), **kind):
    """A serialized SignedTransaction; units are those of a chain."""
    if units:
        kind = {'chain': ledger.TransactionChain(units=list(units))}
    body = serialize(ledger.ClientTransaction(sender_id=sender.id, other_signatory_ids=[p.id for p in others], network='local-testing',
                                              sequence_number=sequence or 0, chained_unit=sequence is None, **kind))
    data = b''.join(hashlib.sha256(part).digest() for part in (body, *units)) if units else body
    return serialize(ledger.SignedTransaction(serialized_client_transaction=body, sender_signature=sender.sign(data),
                                              other_signatures=[p.sign(data) for p in others]))


class Bench:
    def __init__(self, team, token=None):
        self.sdk = client(team, token)
        self.endpoint = next(iter(self.sdk.list_endpoints(parent='projects/tenkacloud-local/locations/us-central1', retry=None))).name

    def state(self, digest):
        query = ledger.ClientQuery(transaction_state_query=ledger.TransactionStateQuery(transaction_digest_hex=digest))
        attempt, = self.query(query).transaction_state.transaction_attempts
        assert attempt.status == ledger.TransactionAttempt.TransactionStatus.FINALIZED
        return attempt.proof_of_inclusion.transaction_certificate

    def query(self, query, signature=b''):
        request = serialize(ledger.SignedQueryRequest(serialized_client_query=serialize(query), sender_signature=signature))
        return self.sdk.query_data(request=ledger.QueryDataRequest(endpoint=self.endpoint, serialized_signed_query_request=request), retry=None)

    def send(self, raw):
        return self.sdk.submit_transaction(request=ledger.SubmitTransactionRequest(endpoint=self.endpoint, serialized_signed_transaction=raw),
                                           retry=None).transaction_digest_hex

    def run(self, sender, others=(), code=0, **kind):
        raw = signed(sender, others, sequence=sender.sequence, **kind)
        digest = self.send(raw)
        assert digest == hashlib.sha256(raw).hexdigest()
        sender.sequence += 1
        certificate = self.state(digest)
        status = certificate.transaction_effects.status
        assert status.code == code, (kind, status)
        return certificate

    def create(self, sender, name, **fields):
        """Creates an account with a new key and returns its party."""
        party = Party()
        certificate = self.run(sender, **{f'create_{name}_transaction': {'public_key': party.pem, 'key_format': P256, **fields}})
        event, = certificate.events
        assert event.type_ == 'transaction_output'
        party.id = event.attributes[0].value
        return party

    def account(self, account_id, by=None, round_id=0):
        query = ledger.ClientQuery(account_query=ledger.AccountQuery(account_id=account_id, round_id=round_id))
        if by is None:
            return self.query(query)
        query.sender_id, query.expire_time = by.id, {'seconds': int(time.time()) + 60}
        return self.query(query, by.sign(serialize(query)))

    def balance(self, party):
        return self.account(party.id, party).account.user_details.balance.value


def refused(kind, action):
    try:
        action()
    except kind:
        return
    raise AssertionError(f'expected {kind.__name__}')


def value(n):
    return {'value': n}


def check(team, other):
    platform = Party('platform-operator')
    key = Path(team.directory, 'operator.pem')
    key.write_bytes(platform.pem)
    team.extra_args = ('--universal-ledger-operator-key-file', str(key))
    team.start()
    other.start()
    assert ['gcpUniversalLedger' in t.control('GET', '/_simulator/v1/capabilities') for t in (team, other)] == [True, False]
    b = Bench(team)
    usd = b.create(platform, 'currency_operator', currency_code='USD')
    house = b.create(usd, 'clearinghouse', settlement_mode=ledger.SettlementMode.SETTLEMENT_MODE_DEFERRED)
    north, south = b.create(usd, 'token_manager'), b.create(usd, 'token_manager')
    manager = b.create(usd, 'account_manager', default_token_manager_id=north.id)
    roles = [ledger.Role.ROLE_PAYER, ledger.Role.ROLE_RECEIVER]
    ana = b.create(manager, 'account', roles=roles, account_comment='Ana')
    ben = b.create(manager, 'account', roles=roles, token_manager_id=south.id)

    mint = {'mint_amount': value(500), 'beneficiary_id': ana.id}
    b.run(north, code=9, mint_transaction=mint)  # no issuance limit yet
    b.run(house, increase_token_issuance_limit_transaction={'token_manager_id': north.id, 'amount': value(500)})
    b.run(north, mint_transaction=mint)
    b.run(ana, transfer_transaction={'beneficiary_id': ben.id, 'amount': value(200)})
    b.run(ana, code=9, transfer_transaction={'beneficiary_id': ben.id, 'amount': value(301)})
    assert (b.balance(ana), b.balance(ben)) == (300, 200)

    debt, = b.account(house.id, house).account.clearinghouse_details.balances
    assert (debt.balance_payer_id, debt.balance_receiver_id, debt.balance.value) == (north.id, south.id, 200)
    round_id = b.account(house.id).account.round_id
    b.run(house, settlement_request_transaction={'payer_id': north.id, 'beneficiary_id': south.id, 'balance': value(200), 'round_id': round_id})
    issued = [b.account(p.id, p).account.token_manager_details.issued_tokens.value for p in (north, south)]
    assert issued == [300, 200], issued
    b.run(south, others=[ben], burn_transaction={'burn_amount': value(50), 'payer_id': ben.id})

    # Both transfers of a chain happen, or none.
    units = [signed(ana, transfer_transaction={'beneficiary_id': ben.id, 'amount': value(300)}),
             signed(ben, transfer_transaction={'beneficiary_id': ana.id, 'amount': value(450)})]
    digest = b.send(signed(manager, others=[ana, ben], sequence=manager.sequence, units=units))
    manager.sequence += 1
    assert b.state(digest).transaction_effects.status.code == 0
    assert (b.balance(ana), b.balance(ben)) == (450, 0)

    # Nobody else signs for an account, and nobody else reads its balance.
    forged = signed(ana, sequence=ana.sequence, transfer_transaction={'beneficiary_id': ben.id, 'amount': value(1)})
    stranger = ledger.SignedTransaction.deserialize(forged)
    stranger.sender_signature = ben.sign(stranger.serialized_client_transaction)
    refused(exceptions.BadRequest, lambda: b.send(serialize(stranger)))
    hidden = b.account(ana.id)
    assert hidden.redacted_fields[0].redacted_path.paths == ['account.user_details.balance'], hidden.redacted_fields
    assert hidden.account.comment == 'Ana' and hidden.account.public_key == ana.pem
    refused(exceptions.MethodNotImplemented, lambda: b.run(ana, invoke_contract_method_transaction={'contract_id': 'x', 'method_name': 'y'}))

    # Only the project owner reaches the API, and another team has no ledger.
    team.control('PUT', f'/_simulator/v1/iam/principals/{OUTSIDER}/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
    outsider = team.control('POST', '/_simulator/v1/access', {'Principal': OUTSIDER})['AccessToken']
    refused(exceptions.Forbidden, lambda: Bench(team, outsider))
    refused(exceptions.Forbidden, lambda: Bench(other))

    # The ledger stays without the flag, and does not start with another key.
    team.stop()
    team.extra_args = ()
    team.start()
    b = Bench(team)
    assert b.balance(ana) == 450 and b.state(digest).transaction_digest_hex == digest
    b.run(ana, transfer_transaction={'beneficiary_id': ben.id, 'amount': value(50)})
    assert b.balance(ana) == 400
    team.stop()
    key.write_bytes(Party().pem)
    again = subprocess.run([str(BINARY), '--listen', '127.0.0.1:0', '--state', str(team.database), '--token-file', str(team.token_file),
                            '--universal-ledger-operator-key-file', str(key)], cwd=team.directory, capture_output=True, text=True, timeout=30)
    assert again.returncode and 'began with another key' in again.stderr, again


if __name__ == '__main__':
    assert importlib.metadata.version('google-cloud-universalledger') == '0.1.2'
    with tempfile.TemporaryDirectory(prefix='tcsim-ledger-a-') as a, tempfile.TemporaryDirectory(prefix='tcsim-ledger-b-') as c:
        teams = LocalTeam(a, BINARY), LocalTeam(c, BINARY)
        try:
            check(*teams)
        finally:
            for team in teams:
                team.stop()
    print('Universal Ledger accounts, tokens, settlement, chains, signatures, restart and isolation passed.')
