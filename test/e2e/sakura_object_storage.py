#!/usr/bin/env python3
"""Sakura Object Storage and AppRun of the built binary, with boto3 for the data API."""
import os
from pathlib import Path
import tempfile
import urllib.error
import urllib.request

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

from sakura_cli import CLI

MANAGE = '/_simulator/providers/sakura/cloud/zone/is1a/api/objectstorage/1.0/'
DATA = '/_simulator/providers/sakura/s3.isk01.sakurastorage.jp'
APPRUN = '/_simulator/providers/sakura/cloud/api/apprun/1.0/apprun/api/'
BIG = 'a//../big'  # a key, not a path to clean


def refused(status, call, **arguments):
    try:
        call(**arguments)
    except ClientError as error:
        got = error.response['ResponseMetadata']['HTTPStatusCode']
        assert got == status, '%s answered %s, want %s: %s' % (call, got, status, error)
        return error.response['Error']['Code']
    raise AssertionError('%s was not refused' % call)


def s3(cli, key, principal='learner', **config):
    """A stock client. Only the token and the exercise identity of the local host are added."""
    client = boto3.client('s3', endpoint_url=cli.origin + DATA, region_name='jp-north-1',
                          aws_access_key_id=key['id'], aws_secret_access_key=key['secret'],
                          config=Config(retries={'total_max_attempts': 1}, proxies={}, s3={'addressing_style': 'path'}, **config))

    def local(request, **_):
        request.headers['X-Simulator-Token'] = cli.token
        request.headers['X-Simulator-Principal'] = principal
    client.meta.events.register('before-send.s3', local)
    return client


def get(cli, url, token):
    request = urllib.request.Request(url, headers={'X-Simulator-Token': cli.token, 'X-Simulator-Principal': 'learner'} if token else {})
    try:
        with cli.opener.open(request, timeout=5) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as error:
        return error.code, error.read()


def object_storage(cli):
    site = cli.call('GET', MANAGE + 'fed/v1/clusters/isk01')['data']
    assert 'http://' + site['s3_endpoint'] == cli.origin + DATA and site['region'] == 'jp-north-1', site
    cli.call('POST', MANAGE + 'isk01/v2/account', status=201)
    root = cli.call('POST', MANAGE + 'isk01/v2/account/keys', status=201)['data']
    for name in ('photos', 'private-notes'):
        cli.call('PUT', MANAGE + 'fed/v1/buckets/' + name, {'cluster_id': 'isk01'}, 201)
    reader = {'display_name': 'reader', 'bucket_controls': [{'bucket_name': 'photos', 'can_read': True, 'can_write': False}]}
    permission = cli.call('POST', MANAGE + 'isk01/v2/permissions', reader, 201)['data']['id']
    reading = cli.call('POST', MANAGE + 'isk01/v2/permissions/%d/keys' % permission, status=201)['data']
    owner, guest = s3(cli, root), s3(cli, reading)

    assert [b['Name'] for b in owner.list_buckets()['Buckets']] == ['photos', 'private-notes']
    owner.put_object(Bucket='photos', Key='日本 語/a+b.txt', Body=b'hello', ContentType='text/plain', Metadata={'kind': 'text'}, Tagging='a=1&b=2')
    read = guest.get_object(Bucket='photos', Key='日本 語/a+b.txt')
    assert read['Body'].read() == b'hello' and read['Metadata'] == {'kind': 'text'} and read['TagCount'] == 2, read
    assert guest.get_object(Bucket='photos', Key='日本 語/a+b.txt', Range='bytes=1-2')['Body'].read() == b'el'
    refused(304, guest.head_object, Bucket='photos', Key='日本 語/a+b.txt', IfNoneMatch=read['ETag'])
    assert refused(403, guest.put_object, Bucket='photos', Key='x', Body=b'') == 'AccessDenied'
    refused(403, guest.delete_object, Bucket='photos', Key='日本 語/a+b.txt')
    refused(403, guest.list_objects_v2, Bucket='private-notes')
    refused(403, guest.list_buckets)
    refused(403, guest.copy_object, Bucket='photos', Key='x', CopySource='private-notes/x')
    assert refused(403, s3(cli, {**root, 'secret': 'dummy/wrong'}).list_buckets) == 'SignatureDoesNotMatch'
    assert refused(403, s3(cli, {**root, 'id': 'SAKURASIMUNKNOWN'}).list_buckets) == 'InvalidAccessKeyId'
    refused(403, s3(cli, root, principal='someone-else').list_buckets)
    assert refused(501, owner.create_bucket, Bucket='other', CreateBucketConfiguration={'LocationConstraint': 'jp-north-1'}) == 'NotImplemented'
    refused(501, owner.put_object, Bucket='photos', Key='x', Body=b'', ServerSideEncryption='AES256')
    refused(501, owner.put_bucket_lifecycle_configuration, Bucket='photos', LifecycleConfiguration={'Rules': [{'Status': 'Enabled', 'Filter': {}, 'Expiration': {'Days': 1}}]})
    assert refused(400, owner.put_object, Bucket='photos', Key='x', Body=b'data', ContentMD5='AAAAAAAAAAAAAAAAAAAAAA==') == 'BadDigest'

    # An ACL opens an object to a request without a key, never without the local token.
    plain = cli.origin + DATA + '/photos/open.txt'
    owner.put_object(Bucket='photos', Key='open.txt', Body=b'open')
    assert get(cli, plain, True)[0] == 403
    owner.put_object_acl(Bucket='photos', Key='open.txt', ACL='public-read')
    assert get(cli, plain, True) == (200, b'open') and get(cli, plain, False)[0] == 401
    link = guest.generate_presigned_url('get_object', Params={'Bucket': 'photos', 'Key': '日本 語/a+b.txt'}, ExpiresIn=60)
    assert get(cli, link, True) == (200, b'hello') and get(cli, link, False)[0] == 401
    assert get(cli, link.replace('Expires=60', 'Expires=600'), True)[0] == 403
    assert len(owner.get_object_acl(Bucket='photos', Key='open.txt')['Grants']) == 2

    owner.put_object_tagging(Bucket='photos', Key='open.txt', Tagging={'TagSet': [{'Key': 'k', 'Value': 'v'}]})
    assert owner.get_object_tagging(Bucket='photos', Key='open.txt')['TagSet'] == [{'Key': 'k', 'Value': 'v'}]
    rules = [{'AllowedMethods': ['GET'], 'AllowedOrigins': ['https://example.com'], 'MaxAgeSeconds': 60}]
    refused(404, owner.get_bucket_cors, Bucket='photos')
    owner.put_bucket_cors(Bucket='photos', CORSConfiguration={'CORSRules': rules})
    assert owner.get_bucket_cors(Bucket='photos')['CORSRules'] == rules
    owner.delete_bucket_cors(Bucket='photos')

    owner.put_bucket_versioning(Bucket='photos', VersioningConfiguration={'Status': 'Enabled'})
    first = owner.put_object(Bucket='photos', Key='v', Body=b'1')['VersionId']
    owner.put_object(Bucket='photos', Key='v', Body=b'2')
    marker = owner.delete_object(Bucket='photos', Key='v')
    assert marker['DeleteMarker'] and refused(404, owner.get_object, Bucket='photos', Key='v') == 'NoSuchKey'
    owner.copy_object(Bucket='photos', Key='v2', CopySource={'Bucket': 'photos', 'Key': 'v', 'VersionId': first})
    assert owner.get_object(Bucket='photos', Key='v2')['Body'].read() == b'1'
    owner.delete_object(Bucket='photos', Key='v', VersionId=marker['VersionId'])
    assert owner.get_object(Bucket='photos', Key='v')['Body'].read() == b'2'
    pages = list(owner.get_paginator('list_object_versions').paginate(Bucket='photos', PaginationConfig={'PageSize': 1}))
    assert len(pages) == 5 and sum(len(p.get('Versions', [])) for p in pages) == 5, pages
    keys = [o['Key'] for p in owner.get_paginator('list_objects_v2').paginate(Bucket='photos', PaginationConfig={'PageSize': 1}) for o in p['Contents']]
    assert keys == ['open.txt', 'v', 'v2', '日本 語/a+b.txt'], keys
    assert owner.list_objects(Bucket='photos', Delimiter='/')['CommonPrefixes'] == [{'Prefix': '日本 語/'}]

    big = os.urandom(5 << 20) + b'end'
    upload = owner.create_multipart_upload(Bucket='photos', Key=BIG)['UploadId']
    parts = [owner.upload_part(Bucket='photos', Key=BIG, UploadId=upload, PartNumber=n + 1, Body=body)['ETag'] for n, body in enumerate((big[:5 << 20], b'end'))]
    assert owner.list_multipart_uploads(Bucket='photos')['Uploads'][0]['UploadId'] == upload
    assert len(owner.list_parts(Bucket='photos', Key=BIG, UploadId=upload, MaxParts=1)['Parts']) == 1
    joined = owner.complete_multipart_upload(Bucket='photos', Key=BIG, UploadId=upload, MultipartUpload={'Parts': [{'PartNumber': n + 1, 'ETag': tag} for n, tag in enumerate(parts)]})
    assert joined['ETag'].endswith('-2"') and owner.get_object(Bucket='photos', Key=BIG)['Body'].read() == big
    refused(400, owner.put_object, Bucket='photos', Key='x', Body=bytes((8 << 20) + 1))
    return root, reading, big


def apprun(cli):
    cli.call('GET', APPRUN + 'applications', status=403)
    cli.call('POST', APPRUN + 'user', status=201)
    body = {'name': 'web', 'timeout_seconds': 60, 'port': 8080, 'min_scale': 0, 'max_scale': 1, 'components': [
        {'name': 'c', 'max_cpu': '0.5', 'max_memory': '1Gi', 'deploy_source': {'container_registry': {'image': 'example.sakuracr.jp/web:1'}},
         'secret': [{'key': 'K', 'value': 'dummy-value-not-kept'}]}]}
    app = cli.call('POST', APPRUN + 'applications', body, 201)
    assert app['status'] == 'UnHealthy' and app['public_url'] == '' and app['components'][0]['secret'] == [{'key': 'K'}], app
    assert 'no container' in cli.call('GET', APPRUN + 'applications/' + app['id'] + '/status')['message']
    cli.call('GET', APPRUN + 'applications', status=403, principal='someone-else')
    cli.call('GET', APPRUN + 'applications', status=401, token='wrong')
    return app['id']


def main():
    binary = os.environ['SIMULATOR_BINARY']
    with tempfile.TemporaryDirectory() as directory:
        cli = CLI(binary, directory, 'team-a')
        try:
            root, reading, big = object_storage(cli)
            app = apprun(cli)
        finally:
            cli.close()
        assert b'dummy-value-not-kept' not in b''.join(p.read_bytes() for p in Path(directory).glob('state.db*'))
        cli = CLI(binary, directory, 'team-a')
        try:
            owner = s3(cli, root)
            assert owner.get_object(Bucket='photos', Key=BIG)['Body'].read() == big
            assert cli.call('GET', APPRUN + 'applications/' + app)['name'] == 'web'
            cli.call('DELETE', APPRUN + 'applications/' + app, status=204)
            cli.call('DELETE', MANAGE + 'fed/v1/buckets/photos', status=409)
            # Each page is deleted before the next one is asked for.
            for page in owner.get_paginator('list_object_versions').paginate(Bucket='photos', PaginationConfig={'PageSize': 1}):
                gone = [{'Key': o['Key'], 'VersionId': o['VersionId']} for kind in ('Versions', 'DeleteMarkers') for o in page.get(kind, [])]
                assert not owner.delete_objects(Bucket='photos', Delete={'Objects': gone}).get('Errors')
            cli.call('DELETE', MANAGE + 'fed/v1/buckets/photos', status=204)
            refused(404, owner.list_objects_v2, Bucket='photos')
            refused(403, s3(cli, reading).list_objects_v2, Bucket='photos')
            assert cli.call('GET', MANAGE + 'isk01/v2/buckets/private-notes/usage')['data'] == {'num_objects_per_bucket': 0, 'amount_gib_per_bucket': 0}
        finally:
            cli.close()
        # Another team has its own process and state, so it holds none of the keys.
        with tempfile.TemporaryDirectory() as other:
            cli = CLI(binary, other, 'team-b')
            try:
                assert refused(403, s3(cli, root).list_buckets) == 'InvalidAccessKeyId'
                assert cli.call('GET', MANAGE + 'isk01/v2/buckets')['data'] == []
            finally:
                cli.close()
    print('Sakura Object Storage and AppRun: ok')


if __name__ == '__main__':
    main()
