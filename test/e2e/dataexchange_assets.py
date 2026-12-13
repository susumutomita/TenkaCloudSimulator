"""Drive AWS Data Exchange S3 asset jobs through the built binary with boto3.

Flow: PutObject two source objects, import them as assets, list, rename,
export to another bucket and compare every byte, restart the process, read the
same state again, show that a restricted principal's job fails without writing,
that a second team (own process, database, tokens) sees nothing, and clean up.
Run by hand after building dist/tenkacloud-simulator; no CI step runs it.
"""
import json
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError
from aws_catalog import Team

NOCHECKSUM = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required')
BODIES = {'data/a.bin': bytes(range(256)) * 4, 'data/b.txt': 'second é object\n'.encode()}


def wait_state(dx, job, want):
    state = dx.get_job(JobId=job)
    assert state['State'] == want, state
    return state


def refused(code, call):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return error.response
    raise AssertionError(f'expected {code}')


def policy(team, name, statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy',
                 {'Version': '2012-10-17', 'Statement': statements})
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def main():
    with tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            dx, s3 = a.client('dataexchange'), a.client('s3', config=NOCHECKSUM)
            for bucket in ('dx-src', 'dx-dst'):
                s3.create_bucket(Bucket=bucket)
            for key, body in BODIES.items():
                s3.put_object(Bucket='dx-src', Key=key, Body=body)
            ds = dx.create_data_set(AssetType='S3_SNAPSHOT', Name='e2e', Description='bytes')['Id']
            rev = dx.create_revision(DataSetId=ds)['Id']
            ids = {'DataSetId': ds, 'RevisionId': rev}
            sources = [{'Bucket': 'dx-src', 'Key': key} for key in BODIES]
            job = dx.create_job(Type='IMPORT_ASSETS_FROM_S3', Details={'ImportAssetsFromS3': {**ids, 'AssetSources': sources}})['Id']
            wait_state(dx, job, 'WAITING')
            dx.start_job(JobId=job)
            wait_state(dx, job, 'COMPLETED')
            assets = dx.list_revision_assets(**ids)['Assets']
            assert [x['Name'] for x in assets] == ['data/b.txt', 'data/a.bin'], assets
            by_name = {x['Name']: x['Id'] for x in assets}
            assert assets[1]['AssetDetails']['S3SnapshotAsset']['Size'] == len(BODIES['data/a.bin'])
            # The asset keeps its bytes when the source object changes.
            s3.put_object(Bucket='dx-src', Key='data/a.bin', Body=b'overwritten')
            dx.update_asset(**ids, AssetId=by_name['data/a.bin'], Name='renamed/a.bin')
            export = dx.create_job(Type='EXPORT_ASSETS_TO_S3', Details={'ExportAssetsToS3': {**ids, 'AssetDestinations': [
                {'AssetId': by_name['data/a.bin'], 'Bucket': 'dx-dst'},
                {'AssetId': by_name['data/b.txt'], 'Bucket': 'dx-dst', 'Key': 'out/b.txt'}]}})['Id']
            dx.start_job(JobId=export)
            wait_state(dx, export, 'COMPLETED')
            assert s3.get_object(Bucket='dx-dst', Key='renamed/a.bin')['Body'].read() == BODIES['data/a.bin']
            assert s3.get_object(Bucket='dx-dst', Key='out/b.txt')['Body'].read() == BODIES['data/b.txt']
            # A restricted principal reads only src and writes only out/*: the export fails and writes nothing.
            token = policy(a, 'dx-limited', [
                {'Effect': 'Allow', 'Action': 'dataexchange:*', 'Resource': '*'},
                {'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::dx-src/*'},
                {'Effect': 'Allow', 'Action': 's3:PutObject', 'Resource': 'arn:aws:s3:::dx-dst/out/*'}])
            limited = a.client('dataexchange', token)
            denied = limited.create_job(Type='EXPORT_ASSETS_TO_S3', Details={'ExportAssetsToS3': {**ids, 'AssetDestinations': [
                {'AssetId': by_name['data/b.txt'], 'Bucket': 'dx-dst', 'Key': 'out/ok.txt'},
                {'AssetId': by_name['data/a.bin'], 'Bucket': 'dx-dst', 'Key': 'forbidden.bin'}]}})['Id']
            limited.start_job(JobId=denied)
            state = wait_state(limited, denied, 'ERROR')
            assert state['Errors'][0]['Code'] == 'ACCESS_DENIED_EXCEPTION', state
            refused('NoSuchKey', lambda: s3.get_object(Bucket='dx-dst', Key='out/ok.txt'))
            nobody = policy(a, 'dx-nobody', [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}])
            refused('AccessDeniedException', lambda: a.client('dataexchange', nobody).list_jobs())
            waiting = dx.create_job(Type='IMPORT_ASSETS_FROM_S3', Details={'ImportAssetsFromS3': {**ids, 'AssetSources': sources[:1]}})['Id']
            a.stop()
            a.start()
            dx, s3 = a.client('dataexchange'), a.client('s3', config=NOCHECKSUM)
            wait_state(dx, waiting, 'WAITING')
            assert len(dx.list_revision_assets(**ids)['Assets']) == 2
            assert s3.get_object(Bucket='dx-dst', Key='renamed/a.bin')['Body'].read() == BODIES['data/a.bin']
            dx.cancel_job(JobId=waiting)
            wait_state(dx, waiting, 'CANCELLED')
            refused('ConflictException', lambda: dx.start_job(JobId=waiting))
            # Another team has its own database: nothing here exists there.
            other = b.client('dataexchange')
            refused('ResourceNotFoundException', lambda: other.get_job(JobId=job))
            assert other.list_data_sets()['DataSets'] == []
            # Cleanup: the revision takes its assets and jobs with it.
            dx.delete_revision(DataSetId=ds, RevisionId=rev)
            dx.delete_data_set(DataSetId=ds)
            assert dx.list_jobs()['Jobs'] == []
            for bucket, keys in (('dx-src', list(BODIES)), ('dx-dst', ['renamed/a.bin', 'out/b.txt'])):
                for key in keys:
                    s3.delete_object(Bucket=bucket, Key=key)
                s3.delete_bucket(Bucket=bucket)
            print('Data Exchange asset jobs round-tripped through boto3, a restart and two teams')
        finally:
            a.stop()
            b.stop()


if __name__ == '__main__':
    main()
