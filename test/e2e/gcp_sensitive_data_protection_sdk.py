"""Sensitive Data Protection through the official discovery client against two real binaries.

cryptography checks the hashes and opens the tokens. Templates survive a restart,
another subject and another team see nothing, and no byte of the state files or
of the log has the inspected text. The client is google-api-python-client with
its pinned static discovery document. No Google account or network is used.
"""
import base64
import hashlib
import hmac
import json
from pathlib import Path
import sqlite3
import tempfile

from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.ciphers.aead import AESSIV
from cryptography.hazmat.primitives.kdf.hkdf import HKDF
from googleapiclient.errors import HttpError

from aws_catalog import Team
from gcp_catalog_fixtures import client

PROJECT = 'projects/tenkacloud-local'
API = {'api': 'dlp.v2'}
MAIL, CARD = 'hanako.unusual@example.co.jp', '4111 1111 1111 1111'
TEXT = f'連絡先は{MAIL}、カードは {CARD} です。'
KEY = b'0123456789abcdef0123456789abcdef'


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


def b64(data):
    return base64.b64encode(data).decode()


def names(*all_names):
    return [{'name': name} for name in all_names]


def outsider(team):
    """A token of another subject of the same team, which may do everything in AWS."""
    team.control('PUT', '/_simulator/v1/iam/principals/dlp-outsider/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
    return team.control('POST', '/_simulator/v1/access', {'Principal': 'dlp-outsider'})['AccessToken']


def inspect(dlp):
    listed = {t['name'] for t in do(dlp.infoTypes().list(languageCode='ja'))['infoTypes']}
    assert {'EMAIL_ADDRESS', 'JAPAN_INDIVIDUAL_NUMBER'} <= listed and 'PERSON_NAME' not in listed, listed
    assert len(do(dlp.locations().infoTypes().list(parent='locations/us-east1'))['infoTypes']) == len(listed)
    content = dlp.projects().content()
    config = {'infoTypes': names('EMAIL_ADDRESS', 'CREDIT_CARD_NUMBER'), 'includeQuote': True}
    found = do(content.inspect(parent=PROJECT, body={'item': {'value': TEXT}, 'inspectConfig': config}))['result']['findings']
    for finding, name, quote in zip(found, ('EMAIL_ADDRESS', 'CREDIT_CARD_NUMBER'), (MAIL, CARD), strict=True):
        place = {k: int(v) for k, v in finding['location']['byteRange'].items()}
        points = {k: int(v) for k, v in finding['location']['codepointRange'].items()}
        assert finding['infoType']['name'] == name and finding['quote'] == quote, finding
        assert TEXT.encode()[place['start']:place['end']].decode() == quote == TEXT[points['start']:points['end']], finding
    for bad in ('4111 1111 1111 1112', 'hanako@'):
        assert do(content.inspect(parent=PROJECT, body={'item': {'value': bad}, 'inspectConfig': config})) == {'result': {}}, bad
    refused(content.inspect(parent=PROJECT, body={'item': {'value': TEXT}, 'inspectConfig': {'infoTypes': names('PERSON_NAME')}}), 400, 'INVALID_ARGUMENT', 'PERSON_NAME')
    refused(dlp.projects().dlpJobs().list(parent=PROJECT), 501, 'UNIMPLEMENTED')


def change(dlp):
    content = dlp.projects().locations().content()
    parent = PROJECT + '/locations/asia-northeast1'
    secret = {'cryptoKey': {'unwrapped': {'key': b64(KEY)}}}
    sealed = {'cryptoDeterministicConfig': {**secret, 'surrogateInfoType': {'name': 'MAIL_TOKEN'}}}
    reply = do(content.deidentify(parent=parent, body={
        'item': {'value': TEXT}, 'inspectConfig': {'infoTypes': names('EMAIL_ADDRESS', 'CREDIT_CARD_NUMBER')},
        'deidentifyConfig': {'infoTypeTransformations': {'transformations': [
            {'infoTypes': names('EMAIL_ADDRESS'), 'primitiveTransformation': sealed},
            {'primitiveTransformation': {'characterMaskConfig': {'numberToMask': -4, 'charactersToIgnore': [{'commonCharactersToIgnore': 'WHITESPACE'}]}}}]}}}))
    hidden = reply['item']['value']
    assert '**** **** **** 1111' in hidden and MAIL not in hidden and reply['overview']['transformedBytes'] == str(len(MAIL) + len(CARD)), reply
    token = hidden.split('):')[1].split('、')[0]
    raw = base64.b64decode(token, validate=True)
    long = HKDF(hashes.SHA256(), 64, None, b'').derive(KEY)
    assert hidden.startswith(f'連絡先はMAIL_TOKEN({len(token)}):') and raw[0] == 1 and AESSIV(long).decrypt(raw[1:], [b'']).decode() == MAIL, hidden

    back = {'item': {'value': hidden}, 'inspectConfig': {'customInfoTypes': [{'infoType': {'name': 'MAIL_TOKEN'}, 'surrogateType': {}}]},
            'reidentifyConfig': {'infoTypeTransformations': {'transformations': [{'primitiveTransformation': sealed}]}}}
    assert do(content.reidentify(parent=parent, body=back))['item']['value'] == hidden.replace(f'MAIL_TOKEN({len(token)}):{token}', MAIL)
    back['item'] = {'value': hidden.replace(token, token[:-2] + ('A' if token[-2] != 'A' else 'B') + token[-1])}
    refused(content.reidentify(parent=parent, body=back), 400, 'INVALID_ARGUMENT', 'not made with this key')

    def cell(kind, value):
        return {kind + 'Value': value}
    table = {'headers': names('user', 'mail', 'age', 'day'), 'rows': [
        {'values': [cell('string', 'u1'), cell('string', MAIL), cell('integer', '34'), cell('date', {'year': 2026, 'month': 1, 'day': 31})]},
        {'values': [cell('string', 'u1'), cell('string', MAIL), cell('integer', '95'), cell('date', {'year': 2026, 'month': 2, 'day': 2})]}]}
    column = [('mail', {'cryptoHashConfig': secret}), ('age', {'fixedSizeBucketingConfig': {'lowerBound': cell('integer', '0'), 'upperBound': cell('integer', '100'), 'bucketSize': 10}}),
              ('day', {'dateShiftConfig': {'lowerBoundDays': -100, 'upperBoundDays': 100, 'context': {'name': 'user'}, **secret}})]
    fields = [{'fields': names(name), 'primitiveTransformation': how} for name, how in column]
    old = {'expressions': {'conditions': {'conditions': [{'field': {'name': 'age'}, 'operator': 'GREATER_THAN', 'value': cell('integer', '89')}]}}}

    def send(config):
        return do(content.deidentify(parent=parent, body={'item': {'table': table}, 'deidentifyConfig': {'recordTransformations': config}}))['item']['table']['rows']
    rows = send({'fieldTransformations': fields})
    assert rows[0]['values'][1] == cell('string', b64(hmac.new(KEY, MAIL.encode(), hashlib.sha256).digest())) and rows[0]['values'][2] == cell('string', '30-40'), rows
    days = [row['values'][3]['dateValue'] for row in rows]
    assert send({'fieldTransformations': fields}) == rows and len({json.dumps(day) for day in days}) == 2, days
    assert len(send({'fieldTransformations': fields, 'recordSuppressions': [{'condition': old}]})) == 1
    wrapped = {'fields': names('mail'), 'primitiveTransformation': {'cryptoHashConfig': {'cryptoKey': {'kmsWrapped': {'wrappedKey': b64(KEY), 'cryptoKeyName': 'k'}}}}}
    refused(content.deidentify(parent=parent, body={'item': {'table': table}, 'deidentifyConfig': {'recordTransformations': {'fieldTransformations': [wrapped]}}}), 400, 'INVALID_ARGUMENT', 'kmsWrapped')


def templates(team, other, dlp):
    inspects, changes = dlp.projects().inspectTemplates(), dlp.projects().locations().deidentifyTemplates()
    name = PROJECT + '/inspectTemplates/mail'
    made = do(inspects.create(parent=PROJECT, body={'templateId': 'mail', 'inspectTemplate': {'displayName': 'Mail', 'inspectConfig': {'infoTypes': names('EMAIL_ADDRESS')}}}))
    assert made['name'] == name, made
    changed = do(inspects.patch(name=name, body={'updateMask': 'inspectConfig.minLikelihood', 'inspectTemplate': {'inspectConfig': {'minLikelihood': 'LIKELY'}}}))
    assert changed['displayName'] == 'Mail' and changed['inspectConfig'] == {'infoTypes': names('EMAIL_ADDRESS'), 'minLikelihood': 'LIKELY'}, changed
    redact = {'infoTypeTransformations': {'transformations': [{'primitiveTransformation': {'redactConfig': {}}}]}}
    second = do(changes.create(parent=PROJECT + '/locations/us-east1', body={'deidentifyTemplate': {'deidentifyConfig': redact}}))['name']
    refused(changes.create(parent=PROJECT + '/locations/us-east1', body={'deidentifyTemplate': {'deidentifyConfig': {'recordTransformations': {'fieldTransformations': [
        {'fields': names('a'), 'primitiveTransformation': {'cryptoHashConfig': {'cryptoKey': {'unwrapped': {'key': b64(KEY)}}}}}]}}}}), 400, 'INVALID_ARGUMENT', 'does not store keys')

    stranger = client(team, API, outsider(team))
    refused(stranger.projects().inspectTemplates().get(name=name), 403, 'PERMISSION_DENIED', 'dlp.inspectTemplates.get')
    refused(stranger.projects().content().inspect(parent=PROJECT, body={'item': {'value': 'x'}}), 403, 'PERMISSION_DENIED', 'dlp.content.inspect')
    refused(stranger.infoTypes().list(), 403, 'PERMISSION_DENIED')
    elsewhere = client(other, API).projects().inspectTemplates()
    assert do(elsewhere.list(parent=PROJECT)) == {}, 'another team sees the template'
    refused(elsewhere.get(name=name), 404, 'NOT_FOUND')

    dlp.close()  # the connection of the first process
    team.stop()
    team.start()
    body = {'item': {'value': TEXT}, 'inspectTemplateName': name, 'deidentifyTemplateName': second}
    assert do(dlp.projects().content().deidentify(parent=PROJECT, body=body))['item']['value'] == TEXT.replace(MAIL, '')
    do(inspects.delete(name=name))
    do(changes.delete(name=second))
    refused(inspects.get(name=name), 404, 'NOT_FOUND')
    refused(dlp.projects().content().deidentify(parent=PROJECT, body=body), 404, 'NOT_FOUND')


def run():
    with tempfile.TemporaryDirectory(prefix='tcsim-dlp-a-') as a, tempfile.TemporaryDirectory(prefix='tcsim-dlp-b-') as b:
        team, other = Team(a), Team(b)
        team.start()
        try:
            other.start()
            try:
                dlp = client(team, API)
                inspect(dlp)
                change(dlp)
                templates(team, other, dlp)
            finally:
                other.stop()
        finally:
            team.stop()
        with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as db:
            assert db.execute('SELECT count(*) FROM gcp_dlp_templates').fetchone()[0] == 0
        for file in Path(a).iterdir():
            data = file.read_bytes()
            assert not any(part in data for part in (MAIL.encode(), CARD.encode(), KEY, b64(KEY).encode())), f'{file.name} keeps the inspected text or a key'
    print(json.dumps({'gcpSensitiveDataProtection': 'PASS', 'services': ['dlp.v2'], 'externalCloud': False}))


if __name__ == '__main__':
    run()
