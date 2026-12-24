"""Produce, observe and retire the native S3 and CUR inputs of a Cost Explorer exercise."""
from datetime import datetime, timedelta, timezone
import gzip
import csv
import io
import json
import time
import zipfile

from botocore.config import Config

FLAGS = ('--ce-s3-microusd-per-byte-day=1000',)
SOURCE = 'ce-observed-workload'
DESTINATION = 'ce-delivered-reports'
NAME = 'ce-observed-bytes'


def utc_period(days_ago=0):
    day = datetime.now(timezone.utc).date() - timedelta(days=days_ago)
    return {'Start': day.isoformat(), 'End': (day + timedelta(days=1)).isoformat()}


def check_cur_delivery(s3, bucket, body, expected):
    manifest = json.loads(body.read())
    assert manifest['reportKeys'] == [expected['key']]
    assert manifest['compression'] == expected['compression']
    data = s3.get_object(Bucket=bucket, Key=expected['key'])['Body'].read()
    if expected['compression'] == 'ZIP':
        with zipfile.ZipFile(io.BytesIO(data)) as archive:
            filename, = archive.namelist()
            data = archive.read(filename)
    else:
        data = gzip.decompress(data)
    rows = list(csv.DictReader(io.StringIO(data.decode())))
    resource = 'arn:aws:s3:::' + expected['source']
    row, = [row for row in rows if row['lineItem/ResourceId'] == resource]
    assert row['lineItem/UsageAmount'] == str(expected['bytes'])
    assert row['lineItem/UsageType'] == 'LocalS3CurrentBytes' and row['pricing/unit'] == 'Bytes'


def capture_twice(team):
    s3 = team.client('s3', config=Config(response_checksum_validation='when_required',
                                         request_checksum_calculation='when_required'))
    cur = team.client('cur')
    for name in (SOURCE, DESTINATION):
        s3.create_bucket(Bucket=name)
    s3.put_bucket_tagging(Bucket=SOURCE, Tagging={'TagSet': [{'Key': 'owner', 'Value': 'exercise'}]})
    definition = {'ReportName': NAME, 'Format': 'textORcsv', 'Compression': 'GZIP', 'TimeUnit': 'DAILY',
                  'AdditionalSchemaElements': ['RESOURCES'], 'S3Bucket': DESTINATION, 'S3Prefix': 'results',
                  'S3Region': 'us-east-1', 'ReportVersioning': 'OVERWRITE_REPORT'}
    for payload in (b'ABC', b'ABCDEFG'):
        s3.put_object(Bucket=SOURCE, Key='sample', Body=payload)
        if len(payload) == 3:
            cur.put_report_definition(ReportDefinition=definition)
            first_second = int(time.time())
        else:
            deadline = time.monotonic() + 3
            while int(time.time()) <= first_second:
                assert time.monotonic() < deadline
                time.sleep(0.05)
            cur.modify_report_definition(ReportName=NAME, ReportDefinition=definition)
        objects = s3.list_objects_v2(Bucket=DESTINATION)['Contents']
        manifest_key, = [o['Key'] for o in objects if o['Key'].endswith('-Manifest.json')]
        manifest = json.loads(s3.get_object(Bucket=DESTINATION, Key=manifest_key)['Body'].read())
        body = s3.get_object(Bucket=DESTINATION, Key=manifest['reportKeys'][0])['Body'].read()
        row, = list(csv.DictReader(io.StringIO(gzip.decompress(body).decode())))
        assert row['lineItem/ResourceId'] == 'arn:aws:s3:::' + SOURCE
        assert int(row['lineItem/UsageAmount']) == len(payload)
    return {'cePeriod': utc_period(), 'cePastPeriod': utc_period(days_ago=2)}


def cleanup(team):
    team.client('cur').delete_report_definition(ReportName=NAME)
    s3 = team.client('s3')
    for name in (SOURCE, DESTINATION):
        for item in s3.list_objects_v2(Bucket=name).get('Contents', []):
            s3.delete_object(Bucket=name, Key=item['Key'])
        s3.delete_bucket(Bucket=name)
