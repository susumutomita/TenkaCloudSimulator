"""Drive OpenSearch Service domains, their access policy, indexes and documents across a restart.

Domains and indexes go through boto3. The domain endpoint speaks the OpenSearch
REST API, for which boto3 has no client, so those requests are signed for the
es service with botocore's SigV4 signer and sent with urllib. The endpoint of
an OpenSearch Serverless collection is driven the same way for aoss.
"""
import json
import tempfile
import urllib.error
import urllib.request

from botocore.auth import SigV4Auth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials
from botocore.exceptions import ClientError

from aws_catalog import Team, call


def http(team, method, url, body=None, region='us-east-1', service='es', token=None):
    """Send one SigV4 request for the service and return (status, decoded JSON body)."""
    data = None if body is None else json.dumps(body).encode()
    request = AWSRequest(method=method, url=url, data=data, headers={'Content-Type': 'application/json'})
    SigV4Auth(Credentials('TCSIMCATALOG', 'dummy-local-only'), service, region).add_auth(request)
    headers = dict(request.headers.items())
    headers['X-Simulator-Token'] = token or team.token
    try:
        with urllib.request.urlopen(urllib.request.Request(url, data=data, method=method, headers=headers), timeout=10) as reply:
            return reply.status, json.loads(reply.read())
    except urllib.error.HTTPError as error:
        return error.code, json.loads(error.read())


def refused(function, code, status):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return
    raise AssertionError('expected ' + code)


def ids(reply):
    status, body = reply
    assert status == 200, reply
    return [hit['_id'] for hit in body['hits']['hits']]


def serverless(team):
    """A collection opened by policies, its documents, and the loss of a permission."""
    client = team.client('opensearchserverless')
    rule = {'ResourceType': 'collection', 'Resource': ['collection/books']}
    encryption = {'Rules': [rule], 'AWSOwnedKey': True}
    call(client, 'create_security_policy', name='books', type='encryption', policy=json.dumps(encryption))
    created = call(client, 'create_collection', name='books', type='SEARCH')['createCollectionDetail']
    endpoint = call(client, 'batch_get_collection', ids=[created['id']])['collectionDetails'][0]['collectionEndpoint']
    assert endpoint == team.endpoint + '/_aoss/us-east-1/' + created['id'], endpoint

    def aoss(method, path, body=None, service='aoss'):
        return http(team, method, endpoint + path, body, service=service)
    novels = {'mappings': {'properties': {'title': {'type': 'text'}}}}
    assert aoss('PUT', '/novels', novels)[0] == 401
    call(client, 'create_security_policy', name='books', type='network', policy=json.dumps([{'Rules': [rule], 'AllowFromPublic': True}]))
    assert aoss('PUT', '/novels', novels)[0] == 403
    grant = [{'Rules': [{'ResourceType': 'index', 'Resource': ['index/books/*'], 'Permission': ['aoss:*']}],
              'Principal': ['arn:aws:iam::000000000000:user/simulator-admin']}]
    call(client, 'create_access_policy', name='books', type='data', policy=json.dumps(grant))
    assert aoss('PUT', '/novels', novels) == (200, {'acknowledged': True, 'index': 'novels'})
    assert aoss('PUT', '/novels/_doc/1', {'title': 'Kokoro'})[0] == 201
    assert aoss('PUT', '/novels/_doc/1', {'title': 'Kokoro'}, 'es')[0] == 403
    query = {'query': {'bool': {'filter': [{'match': {'title': 'kokoro'}}]}}}
    assert ids(aoss('POST', '/novels/_search', query)) == ['1']
    call(client, 'delete_access_policy', name='books', type='data')
    assert aoss('POST', '/novels/_search', query)[0] == 403
    call(client, 'delete_collection', id=created['id'])
    assert aoss('POST', '/novels/_search', query)[0] == 404


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            client = team.client('opensearch')
            domain = call(client, 'create_domain', DomainName='movies', EngineVersion='OpenSearch_2.19')['DomainStatus']
            endpoint = domain['Endpoint']
            assert endpoint.startswith(team.endpoint + '/_opensearch/us-east-1/movies/'), endpoint
            assert call(client, 'describe_domain', DomainName='movies')['DomainStatus']['Endpoint'] == endpoint
            schema = {'mappings': {'properties': {'title': {'type': 'text'}}}}
            assert call(client, 'create_index', DomainName='movies', IndexName='films', IndexSchema=schema)['Status'] == 'CREATED'
            refused(lambda: client.create_index(DomainName='movies', IndexName='films', IndexSchema=schema), 'ResourceAlreadyExistsException', 409)
            added = {'mappings': {'properties': {'genre': {'type': 'keyword'}}}}
            assert call(client, 'update_index', DomainName='movies', IndexName='films', IndexSchema=added)['Status'] == 'UPDATED'
            stored = call(client, 'get_index', DomainName='movies', IndexName='films')['IndexSchema']
            assert stored == {'mappings': {'properties': {'title': {'type': 'text'}, 'genre': {'type': 'keyword'}}}}, stored

            docs = endpoint + '/films/_doc/'
            status, body = http(team, 'PUT', docs + 'm1', {'title': 'The Matrix', 'genre': 'Sci-Fi'})
            assert status == 201 and body == {'_index': 'films', '_id': 'm1', '_version': 1, 'result': 'created'}, body
            assert http(team, 'PUT', docs + 'm2?refresh=true', {'title': 'Matrix Reloaded', 'genre': ['Sci-Fi', 'Action']})[0] == 201
            assert http(team, 'POST', docs + 'm3', {'title': 'Heat', 'genre': 'Crime'})[0] == 201
            status, body = http(team, 'PUT', docs + 'm3', {'title': 'Heat', 'genre': ['Crime', 'Drama']})
            assert status == 200 and body['result'] == 'updated' and body['_version'] == 2, body
            status, body = http(team, 'GET', docs + 'm3')
            assert status == 200 and body['found'] and body['_source'] == {'title': 'Heat', 'genre': ['Crime', 'Drama']}, body

            search = endpoint + '/films/_search'
            assert ids(http(team, 'GET', search)) == ['m1', 'm2', 'm3']
            match = {'query': {'bool': {'filter': [{'match': {'title': 'MATRIX'}}, {'term': {'genre': 'Sci-Fi'}}]}}}
            status, body = http(team, 'POST', search, match)
            assert ids((status, body)) == ['m1', 'm2'] and body['hits']['total'] == {'value': 2, 'relation': 'eq'}, body
            assert body['hits']['max_score'] == 0.0 and body['hits']['hits'][0]['_source']['title'] == 'The Matrix', body
            page = {'query': {'constant_score': {'filter': {'term': {'genre': 'Action'}}}}, 'from': 0, 'size': 1}
            assert ids(http(team, 'POST', search, page)) == ['m2']
            # Refusals: an unmapped field, a scored query and an operation that is not served.
            status, body = http(team, 'PUT', docs + 'm4', {'year': '1999'})
            assert status == 400 and body['error']['type'] == 'strict_dynamic_mapping_exception', body
            status, body = http(team, 'POST', search, {'query': {'match': {'title': 'matrix'}}})
            assert status == 400 and body['error']['type'] == 'parsing_exception', body
            status, body = http(team, 'POST', endpoint + '/_bulk', {})
            assert status == 501 and 'not implemented' in body['Message'], body
            assert http(team, 'GET', endpoint + '/absent/_search')[0] == 404
            assert ids(http(team, 'GET', search)) == ['m1', 'm2', 'm3']

            # A participant whose IAM policy names no OpenSearch action reads only what the access policy allows.
            team.control('PUT', '/_simulator/v1/iam/principals/reader/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            reader = team.control('POST', '/_simulator/v1/access', {'Principal': 'reader'})['AccessToken']
            refused(lambda: team.client('opensearch', reader).update_domain_config(DomainName='movies', AccessPolicies=''), 'AccessDeniedException', 403)
            status, body = http(team, 'GET', docs + 'm1', token=reader)
            assert status == 403 and body == {'Message': 'IAM evaluation: implicitDeny'}, body
            arn = 'arn:aws:es:us-east-1:000000000000:domain/movies/films/*'
            policy = json.dumps({'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Principal': {'AWS': 'arn:aws:iam::000000000000:role/reader'}, 'Action': 'es:ESHttpGet', 'Resource': arn},
                {'Effect': 'Deny', 'Principal': '*', 'Action': 'es:ESHttpDelete', 'Resource': arn, 'Condition': {'IpAddress': {'aws:SourceIp': '127.0.0.0/8'}}}]})
            changed = call(client, 'update_domain_config', DomainName='movies', AccessPolicies=policy)['DomainConfig']['AccessPolicies']
            assert changed['Options'] == policy and changed['Status']['UpdateVersion'] == 1, changed
            assert http(team, 'GET', docs + 'm1', token=reader)[0] == 200
            assert http(team, 'PUT', docs + 'm1', {'title': 'Changed'}, token=reader)[0] == 403
            status, body = http(team, 'DELETE', docs + 'm1')
            assert status == 403 and body == {'Message': 'Domain access policy evaluation: explicitDeny'}, body

            team.stop()
            team.start()
            client = team.client('opensearch')
            assert call(client, 'describe_domain_config', DomainName='movies')['DomainConfig']['AccessPolicies'] == changed
            assert http(team, 'DELETE', docs + 'm1')[0] == 403
            call(client, 'update_domain_config', DomainName='movies', AccessPolicies='')
            assert call(client, 'describe_domain', DomainName='movies')['DomainStatus']['Endpoint'] == endpoint
            assert ids(http(team, 'POST', search, match)) == ['m1', 'm2']
            status, body = http(team, 'DELETE', docs + 'm1')
            assert status == 200 and body['result'] == 'deleted' and body['_version'] == 2, body
            status, body = http(team, 'GET', docs + 'm1')
            assert status == 404 and body == {'_index': 'films', '_id': 'm1', 'found': False}, body
            assert http(team, 'DELETE', docs + 'm1')[0] == 404
            assert ids(http(team, 'POST', search, match)) == ['m2']

            # Another Region has its own domain, index and documents.
            other = team.client('opensearch', region='ap-northeast-1')
            far = call(other, 'create_domain', DomainName='movies')['DomainStatus']['Endpoint']
            refused(lambda: other.get_index(DomainName='movies', IndexName='films'), 'ResourceNotFoundException', 409)
            assert http(team, 'GET', far + '/films/_search', region='ap-northeast-1')[0] == 404
            assert http(team, 'GET', search, region='ap-northeast-1')[0] == 404
            call(other, 'delete_domain', DomainName='movies')

            # A deleted domain takes its data along; a recreated one starts empty behind a new endpoint.
            assert call(client, 'delete_index', DomainName='movies', IndexName='films')['Status'] == 'DELETED'
            assert http(team, 'GET', search)[0] == 404
            call(client, 'create_index', DomainName='movies', IndexName='films', IndexSchema=schema)
            assert ids(http(team, 'GET', search)) == []
            assert http(team, 'PUT', docs + 'm9', {'title': 'Ronin'})[0] == 201
            call(client, 'delete_domain', DomainName='movies')
            status, body = http(team, 'GET', search)
            assert status == 404 and 'Message' in body, body
            fresh = call(client, 'create_domain', DomainName='movies')['DomainStatus']['Endpoint']
            assert fresh != endpoint
            refused(lambda: client.get_index(DomainName='movies', IndexName='films'), 'ResourceNotFoundException', 409)
            assert http(team, 'GET', search)[0] == 404
            call(client, 'delete_domain', DomainName='movies')
            serverless(team)
        finally:
            if team.process:
                team.stop()
    print('OpenSearch domains, access policy, indexes, document index, get, search, delete, restart, Region isolation and recreation, and an OpenSearch Serverless collection, passed.')


if __name__ == '__main__':
    main()
