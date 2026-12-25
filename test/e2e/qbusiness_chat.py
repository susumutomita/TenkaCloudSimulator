"""Ask Amazon Q Business about S3 and inline documents with boto3, the built binary and a fake Ollama.

FakeOllama is a test double of the local backend: no real model runs, and no
answer quality is checked. Team a maps local.amazon-q-business to it, team b
starts without a backend. The script ingests inline text, asks with ChatSync,
compares sourceAttributions with the prompt that the backend received, checks
refusals, a participant identity, an unreachable backend and a restart, and
searches the database files for the question and the answer. It also syncs an S3
data source with an execution role, after a denial, a change and a deletion.

Needs boto3 and botocore at the versions pinned in scripts/requirements-test.txt.
"""
import json
import os
import tempfile

from botocore.config import Config

from aws_catalog import Team, call, refused
from bedrock_runtime import REPLY, FakeOllama

QUESTION = 'How many hotel nights are allowed, synthetic-question-7f31?'
KEY = 'local.amazon-q-business'
S3 = Config(s3={'addressing_style': 'path'}, request_checksum_calculation='when_required', response_checksum_validation='when_required')


def flags(ollama):
    return ['--bedrock-runtime-backend', 'ollama', '--bedrock-ollama-url', ollama.url, '--bedrock-model', KEY + '=synthetic:latest']


def setup(team):
    q = team.client('qbusiness')
    app = call(q, 'create_application', displayName='chat', identityType='ANONYMOUS')['applicationId']
    index = call(q, 'create_index', applicationId=app, displayName='index')['indexId']
    call(q, 'create_retriever', applicationId=app, type='NATIVE_INDEX', displayName='retriever',
         configuration={'nativeIndexConfiguration': {'indexId': index}})
    call(q, 'batch_put_document', applicationId=app, indexId=index, documents=[
        {'id': 'travel', 'title': 'Travel handbook', 'contentType': 'PLAIN_TEXT',
         'content': {'blob': b'Hotel stays are limited to three nights.\n\nThe cafeteria serves soup.'},
         'attributes': [{'name': '_source_uri', 'value': {'stringValue': 'https://intranet.example.com/travel'}}]},
        {'id': 'menu', 'contentType': 'PLAIN_TEXT', 'content': {'blob': b'Noodles on Mondays.'}}])
    return app, index


def ask(team, app, ollama, **extra):
    """The answer, and the only message that the backend received for it."""
    before = len(ollama.requests)
    answer = call(team.client('qbusiness'), 'chat_sync', applicationId=app, userMessage=QUESTION, **extra)
    (path, sent), = ollama.requests[before:]
    assert path == '/api/chat' and sent['model'] == 'synthetic:latest' and sent['stream'] is False, sent
    assert answer['systemMessage'] == REPLY + ':' + sent['messages'][-1]['content'], answer
    return answer, sent['messages'][-1]['content']


def grounded(team, app, index, ollama):
    answer, prompt = ask(team, app, ollama)
    source, = answer['sourceAttributions']
    assert source == {'citationNumber': 1, 'title': 'Travel handbook', 'snippet': 'Hotel stays are limited to three nights.',
                      'url': 'https://intranet.example.com/travel', 'documentId': 'travel', 'indexId': index}, source
    assert prompt == '[1] Travel handbook\nHotel stays are limited to three nights.\n\nQuestion: ' + QUESTION, prompt


def sync(q, source, status):
    execution = call(q, 'start_data_source_sync_job', **source)['executionId']
    job = call(q, 'list_data_source_sync_jobs', **source)['history'][0]
    assert job['executionId'] == execution and job['status'] == status, job
    return job


def data_source(team, app, index, ollama):
    """Sync a real local bucket with a role, and answer from what it holds."""
    s3, iam, q = team.client('s3', config=S3), team.client('iam'), team.client('qbusiness')
    s3.create_bucket(Bucket='handbooks')
    s3.put_object(Bucket='handbooks', Key='docs/parking.txt', Body=b'Parking permits are issued at the gate.')
    s3.put_object(Bucket='handbooks', Key='docs/parking.txt.metadata.json', Body=json.dumps(
        {'Title': 'Parking', 'Attributes': {'_source_uri': 'https://intranet.example.com/parking', 'floor': 2}}).encode())
    s3.put_object(Bucket='handbooks', Key='private/pay.txt', Body=b'Parking payroll is secret.')
    trust = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'qbusiness.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}
    role = iam.create_role(RoleName='q-source', AssumeRolePolicyDocument=json.dumps(trust))['Role']['Arn']

    arn = f'arn:aws:qbusiness:us-east-1:000000000000:application/{app}'

    def grant(*targets):
        iam.put_role_policy(RoleName='q-source', PolicyName='source', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
            {'Effect': 'Allow', 'Action': 's3:ListBucket', 'Resource': 'arn:aws:s3:::handbooks'},
            {'Effect': 'Allow', 'Action': ['s3:GetObject', 'qbusiness:BatchPutDocument', 'qbusiness:BatchDeleteDocument'],
             'Resource': ['arn:aws:s3:::handbooks/docs/*', *targets]}]}))

    source = {'applicationId': app, 'indexId': index}
    source['dataSourceId'] = call(q, 'create_data_source', displayName='handbooks', roleArn=role, **source, configuration={
        'type': 'S3', 'syncMode': 'FULL_CRAWL', 'connectionConfiguration': {'repositoryEndpointMetadata': {'BucketName': 'handbooks'}},
        'repositoryConfigurations': {'document': {'fieldMappings': [
            {'indexFieldName': 's3_document_id', 'indexFieldType': 'STRING', 'dataSourceFieldName': 's3_document_id'}]}},
        'additionalProperties': {'inclusionPrefixes': ['docs/']}})['dataSourceId']
    grant(f'{arn}/index/{index}')
    denied = sync(q, source, 'FAILED')
    assert denied['error']['errorMessage'].endswith(f'qbusiness:BatchPutDocument on {arn}.'), denied
    grant(arn, f'{arn}/index/{index}')
    assert sync(q, source, 'SUCCEEDED')['metrics'] == {
        'documentsScanned': '1', 'documentsAdded': '1', 'documentsModified': '0', 'documentsDeleted': '0', 'documentsFailed': '0'}
    answer = call(q, 'chat_sync', applicationId=app, userMessage='parking')
    cited, = answer['sourceAttributions']
    assert cited['datasourceId'] == source['dataSourceId'] and cited['documentId'] == 's3://handbooks/docs/parking.txt', cited
    assert cited['url'] == 'https://intranet.example.com/parking' and 'secret' not in ollama.requests[-1][1]['messages'][-1]['content'], cited
    s3.put_object(Bucket='handbooks', Key='docs/gate.txt', Body=b'The gate opens at eight.')
    s3.delete_object(Bucket='handbooks', Key='docs/parking.txt')
    metrics = sync(q, source, 'SUCCEEDED')['metrics']
    assert (metrics['documentsAdded'], metrics['documentsDeleted']) == ('1', '1'), metrics
    listed = call(q, 'list_documents', applicationId=app, indexId=index, dataSourceIds=[source['dataSourceId']])['documentDetailList']
    assert [d['documentId'] for d in listed] == ['s3://handbooks/docs/gate.txt'], listed
    call(q, 'batch_put_document', applicationId=app, indexId=index, roleArn=role, documents=[
        {'id': 'gate', 'contentType': 'PLAIN_TEXT', 'content': {'s3': {'bucket': 'handbooks', 'key': 'docs/gate.txt'}}}])
    refused('ValidationException', lambda: q.batch_put_document(applicationId=app, indexId=index, roleArn=role, documents=[
        {'id': 'pay', 'contentType': 'PLAIN_TEXT', 'content': {'s3': {'bucket': 'handbooks', 'key': 'private/pay.txt'}}}]), 400)
    return source


def main():
    ollama = FakeOllama()
    with tempfile.TemporaryDirectory() as root:
        teams = {}
        for name in ('a', 'b'):
            os.mkdir(f'{root}/{name}')
            teams[name] = Team(f'{root}/{name}')
        a, b = teams['a'], teams['b']
        try:
            a.start(flags(ollama))
            b.start()
            app, index = setup(a)
            qa, qb = a.client('qbusiness'), b.client('qbusiness')
            grounded(a, app, index, ollama)
            answer, prompt = ask(a, app, ollama, chatMode='CREATOR_MODE')
            assert prompt == QUESTION and answer['sourceAttributions'] == [], answer

            source = data_source(a, app, index, ollama)

            sent = len(ollama.requests)
            nothing = call(qa, 'chat_sync', applicationId=app, userMessage='submarine')
            assert nothing['systemMessage'] == 'No Answer Found' and nothing['sourceAttributions'] == [], nothing
            refused('ValidationException', lambda: qa.chat_sync(applicationId=app, userMessage=QUESTION, conversationId=answer['conversationId'],
                                                                parentMessageId=answer['systemMessageId']), 400)
            refused('ValidationException', lambda: qa.chat_sync(applicationId=app, userMessage=QUESTION, userId='someone'), 400)
            refused('UnknownOperationException', lambda: qa.list_conversations(applicationId=app), 501)
            refused('UnknownOperationException', lambda: qa.list_messages(applicationId=app, conversationId=answer['conversationId']), 501)
            refused('UnknownOperationException', lambda: qb.chat_sync(applicationId=app, userMessage=QUESTION), 501)
            arn = 'arn:aws:qbusiness:us-east-1:000000000000:application/' + app
            policy = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'qbusiness:SearchRelevantContent', 'Resource': arn}]}
            a.control('PUT', '/_simulator/v1/iam/principals/reader/policy', policy)
            reader = a.client('qbusiness', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'reader'})['AccessToken'])
            refused('AccessDeniedException', lambda: reader.chat_sync(applicationId=app, userMessage=QUESTION), 403)
            assert len(ollama.requests) == sent, 'a refused question reached the backend'
            policy['Statement'][0]['Action'] = 'qbusiness:ChatSync'
            a.control('PUT', '/_simulator/v1/iam/principals/reader/policy', policy)
            assert call(reader, 'chat_sync', applicationId=app, userMessage=QUESTION)['sourceAttributions'][0]['documentId'] == 'travel'

            a.stop()
            stored = b''.join(open(entry.path, 'rb').read() for entry in os.scandir(a.directory) if entry.is_file())
            assert b'Hotel stays are limited' in stored, 'the scan does not read the database'
            assert b'synthetic-question-7f31' not in stored and REPLY.encode() not in stored, 'a conversation was stored'
            a.start(flags(ollama))
            grounded(a, app, index, ollama)
            assert len(call(qa, 'list_data_source_sync_jobs', **source)['history']) == 3
            assert call(qa, 'get_data_source', **source)['type'] == 'S3'
            refused('ResourceNotFoundException', lambda: qb.start_data_source_sync_job(**source), 404)
            call(qa, 'delete_data_source', **source)
            assert not call(qa, 'list_documents', applicationId=app, indexId=index, dataSourceIds=[source['dataSourceId']])['documentDetailList']
            ollama.close()
            refused('ExternalResourceException', lambda: qa.chat_sync(applicationId=app, userMessage=QUESTION), 424)
            call(qa, 'delete_application', applicationId=app)
            refused('ResourceNotFoundException', lambda: qa.chat_sync(applicationId=app, userMessage=QUESTION), 404)
        finally:
            for team in teams.values():
                if team.process is not None:
                    team.stop()
    print('Amazon Q Business: answers from a fake local backend with exact attributions, S3 sync with an execution role, refusals, '
          'identity allow and deny, nothing stored, restart, unreachable backend and cleanup passed. No real model ran.')


if __name__ == '__main__':
    main()
