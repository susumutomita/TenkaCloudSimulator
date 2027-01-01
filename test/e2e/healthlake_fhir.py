"""The FHIR endpoint of Amazon HealthLake data stores through the real binary.

One team stores synthetic patients and observations over the FHIR R4 endpoint
that CreateFHIRDatastore returns, searches them, moves them to a second data
store with an export and an import job, and reads them again after a restart.
It also checks versions, refusals of the bounded subset, a denied caller and
the removal with the data store. No AWS account or network.
"""
import http.client
import json
import tempfile
import time

from botocore.config import Config
from aws_catalog import Team

JSON = {'Content-Type': 'application/fhir+json'}
TRUST = {'Version': '2012-10-17', 'Statement': [
    {'Effect': 'Allow', 'Principal': {'Service': 'healthlake.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}
POLICY = {'Version': '2012-10-17', 'Statement': [
    {'Effect': 'Allow', 'Action': ['s3:ListBucket'], 'Resource': 'arn:aws:s3:::e2e-fhir'},
    {'Effect': 'Allow', 'Action': ['s3:GetObject', 's3:PutObject'], 'Resource': 'arn:aws:s3:::e2e-fhir/*'},
    {'Effect': 'Allow', 'Action': ['kms:DescribeKey', 'kms:GenerateDataKey'], 'Resource': '*'}]}
PATIENT = {'resourceType': 'Patient', 'id': 'p1', 'name': [{'family': 'Synthetic', 'given': ['Ana']}],
           'text': {'status': 'generated', 'div': '<i>&amp;</i>'}, 'birthDate': '1992-02-10', 'active': True}
PULSE = ('{"resourceType":"Observation","status":"final","code":{"coding":[{"system":"http://loinc.org","code":"8867-4"}]},'
         '"subject":{"reference":"Patient/p1"},"effectiveDateTime":"2026-01-02T03:04:05Z","valueQuantity":{"value":72.50}}')


class Store:
    """Requests to one data store, addressed below its endpoint."""

    def __init__(self, team, endpoint, principal=''):
        self.team, self.principal = team, principal
        self.base = endpoint.split(str(team.port), 1)[1]

    def send(self, method, path, body=None, status=200, **headers):
        if isinstance(body, dict):
            body = json.dumps(body)
        scope = 'AWS4-HMAC-SHA256 Credential=TCSIMCATALOG/20260101/us-east-1/healthlake/aws4_request, SignedHeaders=host, Signature=00'
        sent = {'Authorization': scope, 'X-Simulator-Token': self.team.token, **JSON,
                **{name.replace('_', '-'): value for name, value in headers.items()}}
        if self.principal:
            sent['X-Simulator-Principal'] = self.principal
        connection = http.client.HTTPConnection('127.0.0.1', self.team.port, timeout=10)
        connection.request(method, self.base + path, None if body is None else body.encode(), sent)
        answer = connection.getresponse()
        text = answer.read().decode()
        assert answer.status == status, (method, path, answer.status, text)
        if status >= 400:
            assert json.loads(text)['resourceType'] == 'OperationOutcome', text
        connection.close()
        return answer, text

    def found(self, query):
        bundle = json.loads(self.send('GET', query + '&_total=accurate')[1])
        assert bundle['total'] == len(bundle.get('entry', [])), bundle
        return bundle['total']


def create(lake):
    made = lake.create_fhir_datastore(DatastoreTypeVersion='R4')
    return made['DatastoreId'], made['DatastoreEndpoint']


def active(lake, *stores):
    time.sleep(1.2)
    expires = time.monotonic() + 15
    for store in stores:
        while lake.describe_fhir_datastore(DatastoreId=store)['DatastoreProperties']['DatastoreStatus'] != 'ACTIVE':
            assert time.monotonic() < expires, 'the data store did not become active'
            time.sleep(0.2)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            lake = team.client('healthlake')
            (first, endpoint), (second, other) = create(lake), create(lake)
            source, target = Store(team, endpoint), Store(team, other)
            source.send('GET', 'Patient', status=409)
            active(lake, first, second)

            answer, text = source.send('PUT', 'Patient/p1', PATIENT, 201, If_None_Match='*')
            assert answer.headers['ETag'] == 'W/"1"' and answer.headers['Location'] == endpoint + 'Patient/p1/_history/1'
            assert '<i>&amp;</i>' in text, 'markup is stored as sent'
            source.send('PUT', 'Patient/p1', text, 200, If_Match='W/"1"')
            source.send('PUT', 'Patient/p1', text, 412, If_Match='W/"1"')
            _, text = source.send('POST', 'Observation', PULSE, 201)
            assert '72.50' in text, 'a decimal keeps its precision'
            group = json.loads(PULSE.replace('Patient/p1', 'Group/g1').replace('8867-4', 'other')) | {'id': 'z'}
            source.send('PUT', 'Observation/z', group, 201)

            for query, count in {
                    'Patient?name=syn&birthdate=1992': 1, 'Patient?family:exact=synthetic': 0, 'Patient?birthdate=gt1992-02-10': 0,
                    'Patient?active=true&gender:missing=true': 1, 'Observation?code=http://loinc.org|8867-4&patient=p1': 1,
                    'Observation?code=other,8867-4&date=ge2026-01-02&date=lt2026-01-03': 2, 'Observation?code:not=8867-4': 1,
                    'Observation?subject=Group/p1': 0, 'Observation?patient:missing=true': 1, 'Observation?_lastUpdated=sa2026-01-01': 2}.items():
                assert source.found(query) == count, query
            page = json.loads(source.send('GET', 'Observation?_count=1')[1])
            following = page['link'][1]['url'].removeprefix(endpoint)
            assert len(json.loads(source.send('GET', following)[1])['link']) == 1, 'the second page is the last one'
            form = {'Content_Type': 'application/x-www-form-urlencoded'}
            assert endpoint + 'Patient?_id=p1"' in source.send('POST', 'Patient/_search', '_id=p1', **form)[1]

            # What is outside the subset is refused, never ignored.
            for method, path, body, status in [
                    ('GET', 'Patient?phone=1', None, 400), ('GET', 'Observation?date=ap2026', None, 400), ('GET', 'Medication', None, 501),
                    ('GET', 'Patient/p1/_history/1', None, 501), ('POST', 'Patient', PULSE, 400), ('PUT', 'Patient/p2', PATIENT, 400),
                    ('POST', 'Patient', {'resourceType': 'Patient', 'nickname': 'x'}, 400), ('POST', 'Encounter', {'resourceType': 'Encounter', 'status': 'planned'}, 400),
                    ('POST', 'Patient', {'resourceType': 'Patient', 'deceasedBoolean': True, 'deceasedDateTime': '2026'}, 400),
                    ('POST', 'Patient', {'resourceType': 'Patient', 'language': 'a' * (32 << 10)}, 413), ('GET', 'Patient/' + 'a' * 9, None, 404)]:
                source.send(method, path, body, status)
            answer, _ = Store(team, endpoint, 'nobody').send('GET', 'Patient/p1', status=403)
            assert answer.headers['X-Amzn-ErrorType'] == 'AccessDeniedException'

            # Without a checksum, scripts/go_rust_compare.py can translate the ids in an object.
            s3 = team.client('s3', config=Config(request_checksum_calculation='when_required'))
            iam = team.client('iam')
            s3.create_bucket(Bucket='e2e-fhir')
            role = iam.create_role(RoleName='e2e-fhir', AssumeRolePolicyDocument=json.dumps(TRUST))['Role']['Arn']
            iam.put_role_policy(RoleName='e2e-fhir', PolicyName='jobs', PolicyDocument=json.dumps(POLICY))
            key = team.client('kms').create_key()['KeyMetadata']['Arn']
            output = {'S3Configuration': {'S3Uri': 's3://e2e-fhir/out', 'KmsKeyId': key}}
            job = lake.start_fhir_export_job(DatastoreId=first, DataAccessRoleArn=role, OutputDataConfig=output)
            assert job['JobStatus'] == 'COMPLETED', job
            folder = f'out/{first}-FHIR_EXPORT-{job["JobId"]}/'
            for kind in ('Patient', 'Observation'):
                data = s3.get_object(Bucket='e2e-fhir', Key=f'{folder}{kind}/{kind}-0.ndjson')['Body'].read()
                s3.put_object(Bucket='e2e-fhir', Key=f'in/{kind}.ndjson', Body=b'\n\n' + data + b'{"resourceType":"Patient"}')
            job = lake.start_fhir_import_job(DatastoreId=second, DataAccessRoleArn=role, JobOutputDataConfig=output,
                                             InputDataConfig={'S3Uri': 's3://e2e-fhir/in/'})
            assert job['JobStatus'] == 'COMPLETED_WITH_ERRORS', job
            folder = f'out/{second}-FHIR_IMPORT-{job["JobId"]}/'
            manifest = json.loads(s3.get_object(Bucket='e2e-fhir', Key=folder + 'manifest.json')['Body'].read())
            assert manifest['numberOfResourcesImportedSuccessfully'] == 3 and manifest['numberOfResourcesWithCustomerError'] == 2, manifest
            refused = s3.get_object(Bucket='e2e-fhir', Key=folder + 'FAILURE/Patient.ndjson')['Body'].read()
            assert json.loads(refused)['lineId'] == 4, 'blank lines count in the line number'
            described = lake.describe_fhir_import_job(DatastoreId=second, JobId=job['JobId'])['ImportJobProperties']
            assert described['JobProgressReport']['TotalNumberOfResourcesImported'] == 3, described

            target.send('DELETE', 'Patient/p1', status=204)
            target.send('GET', 'Patient/p1', status=410)
            team.stop()
            team.start()
            target.send('GET', 'Patient/p1', status=410)
            source.send('GET', 'Patient/p1')
            team.client('healthlake').delete_fhir_datastore(DatastoreId=first)
            source.send('GET', 'Patient/p1', status=404)
        finally:
            if team.process:
                team.stop()
    print('The FHIR endpoint of Amazon HealthLake passed')


if __name__ == '__main__':
    main()
