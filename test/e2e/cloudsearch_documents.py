"""Drive CloudSearch index fields, document upload, search and delete through boto3 across a restart."""
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team, call


def data_client(team, endpoint, service):
    """A cloudsearchdomain client aimed at an endpoint returned by DescribeDomains."""
    client = team.sdk.client(service, endpoint_url=endpoint, region_name='us-east-1',
                             aws_access_key_id='TCSIMCATALOG', aws_secret_access_key='dummy-local-only',
                             config=Config(retries={'max_attempts': 0}, connect_timeout=2, read_timeout=10))
    event = client.meta.service_model.service_id.hyphenize()
    client.meta.events.register('before-sign.' + event,
                                lambda request, **kwargs: request.headers.add_header('X-Simulator-Token', team.token))
    return client


def refused(function, code, status):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return
    raise AssertionError('expected ' + code)


def ids(result):
    return [hit['id'] for hit in result['hits']['hit']]


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            config = team.client('cloudsearch')
            call(config, 'create_domain', DomainName='movies')
            for name in ('title', 'plot'):
                call(config, 'define_index_field', DomainName='movies',
                     IndexField={'IndexFieldName': name, 'IndexFieldType': 'text'})
            fields = call(config, 'describe_index_fields', DomainName='movies')['IndexFields']
            assert {f['Status']['State'] for f in fields} == {'RequiresIndexDocuments'}
            domain = call(config, 'describe_domains', DomainNames=['movies'])['DomainStatusList'][0]
            assert domain['RequiresIndexDocuments'] and 'DocService' not in domain
            assert sorted(call(config, 'index_documents', DomainName='movies')['FieldNames']) == ['plot', 'title']
            domain = call(config, 'describe_domains', DomainNames=['movies'])['DomainStatusList'][0]
            assert not domain['RequiresIndexDocuments']
            doc_url, search_url = domain['DocService']['Endpoint'], domain['SearchService']['Endpoint']
            assert doc_url.startswith(team.endpoint + '/_cloudsearch/us-east-1/movies/')

            def connect():
                return (data_client(team, doc_url, 'cloudsearchdomain'), data_client(team, search_url, 'cloudsearchdomain'))

            docs, search = connect()
            batch = b'[{"type":"add","id":"m1","fields":{"title":"The Matrix","plot":"A hacker wakes"}},' \
                    b'{"type":"add","id":"m2","fields":{"title":"Matrix Reloaded"}},' \
                    b'{"type":"add","id":"m3","fields":{"title":"Heat"}}]'
            result = docs.upload_documents(documents=batch, contentType='application/json')
            assert result['status'] == 'success' and result['adds'] == 3 and result['deletes'] == 0, result
            assert ids(search.search(query='matrix')) == ['m1', 'm2']
            page = search.search(query='MATRIX', size=1, start=1)
            assert page['hits']['found'] == 2 and ids(page) == ['m2'], page
            assert search.search(query='hacker')['hits']['hit'][0]['fields'] == {'plot': ['A hacker wakes'], 'title': ['The Matrix']}
            refused(lambda: search.search(query='matrix', queryParser='structured'), 'SearchException', 400)
            refused(lambda: docs.upload_documents(documents=b'[{"type":"add","id":"x","fields":{"nope":"a"}}]',
                                                  contentType='application/json'), 'DocumentServiceException', 400)
            assert ids(search.search(query='matrix')) == ['m1', 'm2']

            team.stop()
            team.start()
            config = team.client('cloudsearch')
            docs, search = connect()
            assert ids(search.search(query='matrix')) == ['m1', 'm2']
            result = docs.upload_documents(documents=b'[{"type":"delete","id":"m1"},{"type":"add","id":"m2","fields":{"title":"Reloaded"}}]',
                                           contentType='application/json')
            assert result['adds'] == 1 and result['deletes'] == 1, result
            assert ids(search.search(query='matrix')) == [] and ids(search.search(query='reloaded')) == ['m2']

            other = team.client('cloudsearch', region='ap-northeast-1')
            call(other, 'create_domain', DomainName='movies')
            assert call(other, 'describe_index_fields', DomainName='movies')['IndexFields'] == []
            call(other, 'delete_domain', DomainName='movies')

            call(config, 'delete_domain', DomainName='movies')
            refused(lambda: search.search(query='reloaded'), 'SearchException', 404)
            call(config, 'create_domain', DomainName='movies')
            assert call(config, 'describe_index_fields', DomainName='movies')['IndexFields'] == []
            refused(lambda: search.search(query='reloaded'), 'SearchException', 404)
            call(config, 'delete_domain', DomainName='movies')
        finally:
            if team.process:
                team.stop()
    print('CloudSearch fields, upload, search, delete, restart, Region isolation and recreation passed.')


if __name__ == '__main__':
    main()
