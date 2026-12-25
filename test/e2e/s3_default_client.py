"""S3 through the real binary with an unchanged boto3 client: no checksum option is set.

Checksums, metadata, CopyObject, DeleteObjects and ListObjects, with one
participant whose policy permits only a part of them. No AWS account or network.
"""
import base64
import io
import json
import tempfile
import urllib.error
import urllib.request

from aws_catalog import Team, refused

MIB = 1 << 20
BUCKET = 'default-client'


def checksums(answer):
    return {name: value for name, value in answer.items() if name.startswith('Checksum')}


def transfers(s3):
    """What an upload sends by default comes back, and the SDK verifies it on a read."""
    put = s3.put_object(Bucket=BUCKET, Key='report', Body=b'hello world', Metadata={'Team': 'red', 'empty': ''}, ContentType='text/plain',
                        CacheControl='max-age=60', ContentDisposition='attachment; filename="r.txt"', ContentLanguage='ja', ContentEncoding='identity')
    head = s3.head_object(Bucket=BUCKET, Key='report', ChecksumMode='ENABLED')
    assert checksums(put) == checksums(head) and head['ChecksumType'] == 'FULL_OBJECT' and len(checksums(head)) == 2, head
    assert head['Metadata'] == {'team': 'red', 'empty': ''} and head['ContentDisposition'] == 'attachment; filename="r.txt"', head
    assert (head['CacheControl'], head['ContentLanguage'], head['ContentEncoding'], head['ContentLength']) == ('max-age=60', 'ja', 'identity', 11)
    assert not checksums(s3.head_object(Bucket=BUCKET, Key='report'))
    whole, part = s3.get_object(Bucket=BUCKET, Key='report'), s3.get_object(Bucket=BUCKET, Key='report', Range='bytes=6-')
    assert whole['Body'].read() == b'hello world' and checksums(whole) == checksums(head)
    assert part['Body'].read() == b'world' and part['ContentRange'] == 'bytes 6-10/11' and part['ContentLength'] == 5 and not checksums(part)
    for algorithm in ('SHA1', 'SHA256'):
        sent = s3.put_object(Bucket=BUCKET, Key=algorithm, Body=b'x', ChecksumAlgorithm=algorithm)['Checksum' + algorithm]
        assert s3.head_object(Bucket=BUCKET, Key=algorithm, ChecksumMode='ENABLED')['Checksum' + algorithm] == sent
    # The SDK computes these two with the CRT only, so the check values of the CRC catalogue are sent.
    for name, check in (('ChecksumCRC32C', 'e3069283'), ('ChecksumCRC64NVME', 'ae8b14860a799888')):
        crc = base64.b64encode(bytes.fromhex(check)).decode()
        s3.put_object(Bucket=BUCKET, Key='nvme', Body=b'123456789', **{name: crc})
        assert s3.head_object(Bucket=BUCKET, Key='nvme', ChecksumMode='ENABLED')[name] == crc
    # The SDK waits for 100 Continue on an empty body too, and reuses the connection.
    for body in (b'', b'', b'after'):
        s3.put_object(Bucket=BUCKET, Key='empty', Body=body)
    assert s3.get_object(Bucket=BUCKET, Key='empty')['Body'].read() == b'after'
    refused('BadDigest', lambda: s3.put_object(Bucket=BUCKET, Key='nvme', Body=b'other', ChecksumCRC64NVME=crc), 400)
    refused('MetadataTooLarge', lambda: s3.put_object(Bucket=BUCKET, Key='nvme', Body=b'', Metadata={'k': 'v' * 2048}), 400)

    # upload_fileobj starts a multipart upload at 8 MiB, which is also the largest object here.
    data = bytes(range(256)) * (8 * MIB // 256)
    s3.upload_fileobj(io.BytesIO(data), BUCKET, 'large', ExtraArgs={'Metadata': {'kind': 'large'}})
    head = s3.head_object(Bucket=BUCKET, Key='large', ChecksumMode='ENABLED')
    assert head['ChecksumType'] == 'COMPOSITE' and head['ChecksumCRC32'].endswith('-1') and head['Metadata'] == {'kind': 'large'}, head
    got = io.BytesIO()
    s3.download_fileobj(BUCKET, 'large', got)
    assert got.getvalue() == data
    # A program that starts the upload without an algorithm still sends part checksums by default.
    upload = {'Bucket': BUCKET, 'Key': 'parts', 'UploadId': s3.create_multipart_upload(Bucket=BUCKET, Key='parts')['UploadId']}
    parts = [{'PartNumber': n, 'ETag': s3.upload_part(**upload, PartNumber=n, Body=body)['ETag']} for n, body in ((1, data[:5 * MIB]), (2, b'end'))]
    s3.complete_multipart_upload(**upload, MultipartUpload={'Parts': parts})
    assert s3.get_object(Bucket=BUCKET, Key='parts', Range=f'bytes={5 * MIB}-')['Body'].read() == b'end'
    for kind, algorithm in (('COMPOSITE', 'SHA256'), ('FULL_OBJECT', 'CRC32')):
        upload = {'Bucket': BUCKET, 'Key': 'parts', 'UploadId': s3.create_multipart_upload(Bucket=BUCKET, Key='parts', ChecksumAlgorithm=algorithm, ChecksumType=kind)['UploadId']}
        sent = [{'PartNumber': n, **{k: v for k, v in s3.upload_part(**upload, PartNumber=n, Body=body, ChecksumAlgorithm=algorithm).items() if k in ('ETag', 'Checksum' + algorithm)}}
                for n, body in ((1, data[:5 * MIB]), (2, b'end'))]
        listed = s3.list_parts(**upload)
        assert listed['ChecksumType'] == kind and [p['Checksum' + algorithm] for p in listed['Parts']] == [p['Checksum' + algorithm] for p in sent]
        done = s3.complete_multipart_upload(**upload, MultipartUpload={'Parts': sent}, ChecksumType=kind)
        assert done['ChecksumType'] == kind and done['Checksum' + algorithm].endswith('-2') == (kind == 'COMPOSITE'), done
        assert s3.get_object(Bucket=BUCKET, Key='parts')['Body'].read(5) == data[:5]


def copies(s3):
    source = {'Bucket': BUCKET, 'Key': 'report'}
    copied = s3.copy_object(Bucket=BUCKET, Key='copy with + and 日本', CopySource=source)
    head = s3.head_object(Bucket=BUCKET, Key='copy with + and 日本', ChecksumMode='ENABLED')
    assert head['Metadata']['team'] == 'red' and head['ContentType'] == 'text/plain' and head['CacheControl'] == 'max-age=60'
    assert checksums(copied['CopyObjectResult']) == checksums(head) and copied['CopyObjectResult']['ETag'] == head['ETag'], copied
    s3.copy_object(Bucket=BUCKET, Key='report', CopySource=source, MetadataDirective='REPLACE', Metadata={'v': '2'}, ChecksumAlgorithm='SHA256')
    head = s3.head_object(Bucket=BUCKET, Key='report', ChecksumMode='ENABLED')
    assert head['Metadata'] == {'v': '2'} and 'ChecksumSHA256' in head and 'CacheControl' not in head
    s3.copy({'Bucket': BUCKET, 'Key': 'copy with + and 日本'}, BUCKET, 'managed')
    # A copy of a multipart object is a single part: its ETag and checksum cover the body.
    single = s3.copy_object(Bucket=BUCKET, Key='single', CopySource=f'{BUCKET}/parts')['CopyObjectResult']
    assert '-' not in single['ETag'] and single['ChecksumType'] == 'FULL_OBJECT', single
    refused('InvalidRequest', lambda: s3.copy_object(Bucket=BUCKET, Key='report', CopySource=source), 400)
    refused('PreconditionFailed', lambda: s3.copy_object(Bucket=BUCKET, Key='x', CopySource=source, CopySourceIfNoneMatch=head['ETag']), 412)
    refused('NoSuchKey', lambda: s3.copy_object(Bucket=BUCKET, Key='x', CopySource=f'{BUCKET}/none'), 404)
    refused('NotImplemented', lambda: s3.copy_object(Bucket=BUCKET, Key='x', CopySource=source, TaggingDirective='REPLACE', Tagging='a=b'), 501)


def listing(s3):
    for key in ('list/a', 'list/b', 'list/c/1', 'list/c/2', 'list/d'):
        s3.put_object(Bucket=BUCKET, Key=key, Body=b'')
    page = s3.list_objects(Bucket=BUCKET, Prefix='list/', Delimiter='/', MaxKeys=3)
    assert [o['Key'] for o in page['Contents']] == ['list/a', 'list/b'] and page['NextMarker'] == 'list/c/' and page['IsTruncated']
    rest = s3.list_objects(Bucket=BUCKET, Prefix='list/', Delimiter='/', Marker=page['NextMarker'])
    assert [o['Key'] for o in rest['Contents']] == ['list/d'] and 'CommonPrefixes' not in rest and rest['Marker'] == 'list/c/'
    assert 'NextMarker' not in s3.list_objects(Bucket=BUCKET, Prefix='list/', MaxKeys=1)
    keys = [o['Key'] for p in s3.get_paginator('list_objects').paginate(Bucket=BUCKET, PaginationConfig={'PageSize': 2}) for o in p.get('Contents', [])]
    assert keys == [o['Key'] for o in s3.list_objects_v2(Bucket=BUCKET)['Contents']] and 'copy with + and 日本' in keys


def batches(s3):
    gone = s3.delete_objects(Bucket=BUCKET, Delete={'Objects': [{'Key': 'list/a'}, {'Key': 'never-existed'}]})
    assert gone['Deleted'] == [{'Key': 'list/a'}, {'Key': 'never-existed'}] and 'Errors' not in gone
    s3.put_bucket_versioning(Bucket=BUCKET, VersioningConfiguration={'Status': 'Enabled'})
    version = s3.put_object(Bucket=BUCKET, Key='versioned', Body=b'1', Metadata={'n': '1'})['VersionId']
    second = s3.put_object(Bucket=BUCKET, Key='versioned', Body=b'2')['VersionId']
    [hidden] = s3.delete_objects(Bucket=BUCKET, Delete={'Objects': [{'Key': 'versioned'}]})['Deleted']
    assert hidden['DeleteMarker'] is True and hidden['DeleteMarkerVersionId'] not in (version, second)
    [shown, removed] = s3.delete_objects(Bucket=BUCKET, Delete={'Objects': [
        {'Key': 'versioned', 'VersionId': hidden['DeleteMarkerVersionId']}, {'Key': 'versioned', 'VersionId': second}]})['Deleted']
    assert shown['DeleteMarker'] is True and removed == {'Key': 'versioned', 'VersionId': second}
    assert s3.get_object(Bucket=BUCKET, Key='versioned')['Metadata'] == {'n': '1'}
    restored = s3.copy_object(Bucket=BUCKET, Key='versioned', CopySource={'Bucket': BUCKET, 'Key': 'versioned', 'VersionId': version})
    assert restored['CopySourceVersionId'] == version != restored['VersionId']
    assert 'Deleted' not in s3.delete_objects(Bucket=BUCKET, Delete={'Objects': [{'Key': 'versioned'}], 'Quiet': True})
    refused('NotImplemented', lambda: s3.delete_objects(Bucket=BUCKET, Delete={'Objects': [{'Key': 'report', 'ETag': '"x"'}]}), 501)


def participant(team, s3):
    arn = f'arn:aws:s3:::{BUCKET}'
    team.control('PUT', '/_simulator/v1/iam/principals/copier/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['s3:PutObject', 's3:DeleteObject'], 'Resource': arn + '/mine/*'},
        {'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': arn + '/report'}]})
    user = team.client('s3', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'copier'})['AccessToken'])
    user.copy_object(Bucket=BUCKET, Key='mine/report', CopySource=f'{BUCKET}/report')
    for source in (f'{BUCKET}/large', f'{BUCKET}/none', 'missing-bucket/x'):
        refused('AccessDenied', lambda: user.copy_object(Bucket=BUCKET, Key='mine/x', CopySource=source), 403)
    refused('AccessDenied', lambda: user.copy_object(Bucket=BUCKET, Key='report', CopySource=f'{BUCKET}/report'), 403)
    refused('AccessDenied', lambda: user.list_objects(Bucket=BUCKET), 403)
    answer = user.delete_objects(Bucket=BUCKET, Delete={'Objects': [{'Key': 'mine/report'}, {'Key': 'report'}]})
    assert [d['Key'] for d in answer['Deleted']] == ['mine/report'] and [(e['Key'], e['Code']) for e in answer['Errors']] == [('report', 'AccessDenied')], answer
    assert s3.head_object(Bucket=BUCKET, Key='report')['Metadata'] == {'v': '2'}


def unsigned(team, s3):
    """A browser signs nothing: it never gets the saved headers, nor the policy of the console."""
    etag = s3.put_object(Bucket=BUCKET, Key='page.html', Body=b'<script src="evil.js"></script>', ContentType='text/html',
                         ContentDisposition='inline', CacheControl='max-age=600', ContentEncoding='gzip')['ETag']
    for status, headers in ((200, {}), (206, {'Range': 'bytes=0-3'}), (304, {'If-None-Match': etag}), (412, {'If-Match': '"x"'}), (416, {'Range': 'bytes=99-'})):
        request = urllib.request.Request(f'{team.endpoint}/{BUCKET}/page.html', headers={'X-Simulator-Token': team.token, **headers})
        try:
            answer = urllib.request.urlopen(request)
        except urllib.error.HTTPError as error:
            answer = error
        with answer:
            got = answer.headers
        assert answer.status == status and got['Content-Security-Policy'].startswith("sandbox; default-src 'none'"), (status, answer.status, got)
        assert got['Cache-Control'] == 'no-store' and got['X-Content-Type-Options'] == 'nosniff' and got['Content-Encoding'] is None, got
        assert got['Content-Disposition'] == ('attachment' if status < 400 else None), got


def main():
    with tempfile.TemporaryDirectory(prefix='tenkacloud-s3-default-') as directory:
        team = Team(directory)
        team.start()
        try:
            s3 = team.client('s3')
            assert s3.meta.config.response_checksum_validation == 'when_supported', 'the check needs the default client'
            s3.create_bucket(Bucket=BUCKET)
            for check in (transfers, copies, listing, batches):
                check(s3)
            participant(team, s3)
            unsigned(team, s3)
            before = s3.head_object(Bucket=BUCKET, Key='large', ChecksumMode='ENABLED')
            team.stop()
            team.start()
            after = team.client('s3').head_object(Bucket=BUCKET, Key='large', ChecksumMode='ENABLED')
            assert (before['Metadata'], checksums(before)) == (after['Metadata'], checksums(after)), 'a restart changed saved attributes'
        finally:
            if team.process:
                team.stop()
    print(json.dumps({'s3DefaultClient': 'passed'}))


if __name__ == '__main__':
    main()
