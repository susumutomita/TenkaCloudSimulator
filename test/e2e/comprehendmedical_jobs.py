"""Drive the Amazon Comprehend Medical job lifecycle with boto3 against the built binary.

Every job type is started on synthetic input locations, read back, listed page
by page with filters and refused when stopped. Every job is FAILED: a PHI
detection job because its role does not exist, the others because the simulator
has no clinical model, whose synchronous operations answer 501. The process is restarted and the jobs and a client
request token are still there; a second team's process (its own database and
token authority) sees none of them, and a Region without an endpoint is
refused. Run by hand: python3 -B test/e2e/comprehendmedical_jobs.py
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

ROLE = 'arn:aws:iam::000000000000:role/comprehend-medical'
TYPES = ['entities_detection_v2', 'phi_detection', 'icd10_cm_inference', 'rx_norm_inference', 'snomedct_inference']
SYNTHETIC = 'Synthetic note: example patient reports a headache and takes 200 mg of an example drug.'


def start(cm, kind, **extra):
    args = {'InputDataConfig': {'S3Bucket': 'synthetic-notes', 'S3Key': 'in/'},
            'OutputDataConfig': {'S3Bucket': 'synthetic-results', 'S3Key': 'out/'},
            'DataAccessRoleArn': ROLE, 'LanguageCode': 'en', **extra}
    return getattr(cm, f'start_{kind}_job')(**args)['JobId']


def refused(code, status, function, *args, **kwargs):
    try:
        function(*args, **kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return
    raise AssertionError(f'{function.__name__} unexpectedly succeeded')


def listed(cm, kind, **args):
    ids, pages = [], 0
    while True:
        page = getattr(cm, f'list_{kind}_jobs')(**args)
        ids += [job['JobId'] for job in page['ComprehendMedicalAsyncJobPropertiesList']]
        pages += 1
        if 'NextToken' not in page:
            return ids, pages
        args['NextToken'] = page['NextToken']


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            cm = team.client('comprehendmedical')
            jobs = {}
            for kind in TYPES:
                jobs[kind] = [start(cm, kind, JobName=f'{kind}-{i}') for i in range(3)]
                for job in jobs[kind]:
                    props = getattr(cm, f'describe_{kind}_job')(JobId=job)['ComprehendMedicalAsyncJobProperties']
                    reason = 'does not exist' if kind == 'phi_detection' else 'no Amazon Comprehend Medical analysis engine'
                    assert props['JobStatus'] == 'FAILED' and reason in props['Message'], props
                    assert props['SubmitTime'] <= props['EndTime'] and 'ManifestFilePath' not in props, props
                    refused('InvalidRequestException', 400, getattr(cm, f'stop_{kind}_job'), JobId=job)
                ids, pages = listed(cm, kind, MaxResults=2)
                assert ids == jobs[kind] and pages == 2, (ids, pages)
                ids, _ = listed(cm, kind, Filter={'JobName': f'{kind}-1'})
                assert ids == [jobs[kind][1]], ids
            replay = start(cm, 'phi_detection', ClientRequestToken='e2e-replay')
            assert start(cm, 'phi_detection', ClientRequestToken='e2e-replay') == replay
            refused('ValidationException', 400, cm.list_phi_detection_jobs, Filter={'JobName': 'x', 'JobStatus': 'FAILED'})
            for call in (cm.detect_entities_v2, cm.infer_icd10_cm, cm.infer_rx_norm, cm.infer_snomedct):
                refused('UnknownOperationException', 501, call, Text=SYNTHETIC)
            try:
                team.client('comprehendmedical', region='ap-northeast-1').list_phi_detection_jobs()
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 400, error.response
            else:
                raise AssertionError('a Region without an endpoint answered')

            team.stop()
            team.start()
            cm = team.client('comprehendmedical')
            for kind in TYPES:
                ids, _ = listed(cm, kind)
                assert ids == jobs[kind] + ([replay] if kind == 'phi_detection' else []), ids
            assert start(cm, 'phi_detection', ClientRequestToken='e2e-replay') == replay

            theirs = other.client('comprehendmedical')
            assert listed(theirs, 'phi_detection')[0] == []
            refused('ResourceNotFoundException', 400, theirs.describe_phi_detection_job, JobId=replay)
        finally:
            team.stop()
            other.stop()
    print('Comprehend Medical jobs of all five types were started, read, listed, refused stops and survived a restart; another team sees none of them.')


if __name__ == '__main__':
    main()
