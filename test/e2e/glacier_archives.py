"""Amazon Glacier vault archives through the real binary and the official SDK.

One team process stores two archives, retrieves one with an archive-retrieval
job and lists both with an inventory-retrieval job, waits for the bounded
local job delay, downloads the output and compares every byte, then repeats
the download after a restart. It also checks a denied caller, another Region
and the separation from Amazon S3 storage classes. No AWS account or network.
"""
from io import BytesIO
import json
import tempfile
import time

from botocore.exceptions import ClientError
from botocore.utils import calculate_tree_hash
from aws_catalog import Team, refused

MIB = 1024 * 1024
VAULT = 'e2e-archives'
VAULT_ARN = 'arn:aws:glacier:us-east-1:000000000000:vaults/' + VAULT


def tree_hash(data):
    return calculate_tree_hash(BytesIO(data))


def wait_for(glacier, job):
    expires = time.monotonic() + 30
    while True:
        described = glacier.describe_job(vaultName=VAULT, jobId=job)
        if described['Completed']:
            assert described['StatusCode'] == 'Succeeded' and described['CompletionDate'], described
            return described
        assert described['StatusCode'] == 'InProgress' and 'CompletionDate' not in described, described
        assert time.monotonic() < expires, 'the local job did not complete'
        time.sleep(0.25)


def download(glacier, job, **kwargs):
    response = glacier.get_job_output(vaultName=VAULT, jobId=job, **kwargs)
    return response, response['body'].read()


def main():
    large = bytes((i * 7 + i // 251) % 256 for i in range(2 * MIB + 123))
    small = b'second archive \x00\xff with bytes that are not text'
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            glacier = team.client('glacier')
            glacier.create_vault(vaultName=VAULT)

            # The SDK computes both hashes; the simulator verifies them.
            first = glacier.upload_archive(vaultName=VAULT, archiveDescription='large archive', body=large)
            assert first['ResponseMetadata']['HTTPStatusCode'] == 201 and len(first['archiveId']) == 138, first
            assert first['checksum'] == tree_hash(large)
            assert first['location'] == f"/000000000000/vaults/{VAULT}/archives/{first['archiveId']}"
            second = glacier.upload_archive(vaultName=VAULT, body=small)
            assert second['archiveId'] != first['archiveId'] and second['checksum'] == tree_hash(small)
            refused('InvalidParameterValueException',
                    lambda: glacier.upload_archive(vaultName=VAULT, body=small, checksum=tree_hash(large)))
            refused('InvalidParameterValueException', lambda: glacier.upload_archive(vaultName=VAULT, body=b''))
            refused('ResourceNotFoundException', lambda: glacier.upload_archive(vaultName='missing', body=small))
            # No inventory was taken yet, so the vault still reports none.
            before = glacier.describe_vault(vaultName=VAULT)
            assert before['NumberOfArchives'] == 0 and 'LastInventoryDate' not in before, before

            # A caller without glacier permissions on the vault learns nothing.
            team.control('PUT', '/_simulator/v1/iam/principals/glacier-lister/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'glacier:ListJobs', 'Resource': VAULT_ARN}]})
            lister = team.client('glacier', team.control('POST', '/_simulator/v1/access', {'Principal': 'glacier-lister'})['AccessToken'])

            retrieval = glacier.initiate_job(vaultName=VAULT, jobParameters={
                'Type': 'archive-retrieval', 'ArchiveId': first['archiveId'], 'Tier': 'Expedited', 'Description': 'fetch large'})
            assert retrieval['ResponseMetadata']['HTTPStatusCode'] == 202 and len(retrieval['jobId']) == 92, retrieval
            inventory = glacier.initiate_job(vaultName=VAULT, jobParameters={'Type': 'inventory-retrieval'})
            refused('InvalidParameterValueException', lambda: glacier.get_job_output(vaultName=VAULT, jobId=retrieval['jobId']))
            refused('InvalidParameterValueException', lambda: glacier.initiate_job(vaultName=VAULT, jobParameters={
                'Type': 'select', 'ArchiveId': first['archiveId']}))
            refused('ResourceNotFoundException', lambda: glacier.initiate_job(vaultName=VAULT, jobParameters={
                'Type': 'archive-retrieval', 'ArchiveId': 'A' * 138}))
            assert [j['JobId'] for j in lister.list_jobs(vaultName=VAULT)['JobList']] == [retrieval['jobId'], inventory['jobId']]
            for denied in (lambda: lister.describe_job(vaultName=VAULT, jobId=retrieval['jobId']),
                           lambda: lister.get_job_output(vaultName=VAULT, jobId=retrieval['jobId']),
                           lambda: lister.upload_archive(vaultName=VAULT, body=small),
                           lambda: lister.delete_archive(vaultName=VAULT, archiveId=first['archiveId'])):
                refused('AccessDeniedException', denied, 403)

            described = wait_for(glacier, retrieval['jobId'])
            assert described['Action'] == 'ArchiveRetrieval' and described['ArchiveId'] == first['archiveId'], described
            assert described['ArchiveSizeInBytes'] == len(large) and described['ArchiveSHA256TreeHash'] == tree_hash(large), described
            assert described['RetrievalByteRange'] == f'0-{len(large) - 1}' and described['SHA256TreeHash'] == tree_hash(large), described

            whole, data = download(glacier, retrieval['jobId'])
            assert data == large, 'the downloaded archive differs from the uploaded bytes'
            assert whole['status'] == 200 and whole['checksum'] == tree_hash(large) and whole['acceptRanges'] == 'bytes', whole
            assert whole['contentType'] == 'application/octet-stream' and whole['archiveDescription'] == 'large archive', whole
            aligned, data = download(glacier, retrieval['jobId'], range=f'bytes={MIB}-{2 * MIB - 1}')
            assert data == large[MIB:2 * MIB] and aligned['status'] == 206, aligned
            assert aligned['contentRange'] == f'bytes {MIB}-{2 * MIB - 1}/{len(large)}' and aligned['checksum'] == tree_hash(data), aligned
            partial, data = download(glacier, retrieval['jobId'], range='bytes=5-20')
            assert data == large[5:21] and partial['status'] == 206 and 'checksum' not in partial, partial
            refused('InvalidParameterValueException',
                    lambda: glacier.get_job_output(vaultName=VAULT, jobId=retrieval['jobId'], range=f'bytes=0-{len(large)}'))

            listed = wait_for(glacier, inventory['jobId'])
            assert listed['Action'] == 'InventoryRetrieval' and listed['InventoryRetrievalParameters']['Format'] == 'JSON', listed
            output, inventory_bytes = download(glacier, inventory['jobId'])
            assert output['status'] == 200 and output['contentType'] == 'application/json' and 'checksum' not in output, output
            assert listed['InventorySizeInBytes'] == len(inventory_bytes), listed
            document = json.loads(inventory_bytes)
            after = glacier.describe_vault(vaultName=VAULT)
            assert document['VaultARN'] == VAULT_ARN and document['InventoryDate'] == after['LastInventoryDate'], (document, after)
            assert after['NumberOfArchives'] == 2 and after['SizeInBytes'] == len(large) + len(small), after
            assert [(a['ArchiveId'], a['ArchiveDescription'], a['Size'], a['SHA256TreeHash']) for a in document['ArchiveList']] == [
                (first['archiveId'], 'large archive', len(large), tree_hash(large)),
                (second['archiveId'], '', len(small), tree_hash(small))], document
            assert all(a['CreationDate'].endswith('Z') for a in document['ArchiveList']), document

            # Vaults, archives and jobs belong to their Region.
            west = team.client('glacier', region='us-west-2')
            assert west.list_vaults()['VaultList'] == []
            refused('ResourceNotFoundException', lambda: west.describe_job(vaultName=VAULT, jobId=retrieval['jobId']))
            refused('ResourceNotFoundException', lambda: west.list_jobs(vaultName=VAULT))

            # Amazon S3 storage classes are a separate feature of a separate service.
            s3 = team.client('s3')
            s3.create_bucket(Bucket=VAULT)
            for storage_class in ('GLACIER', 'GLACIER_IR', 'DEEP_ARCHIVE'):
                try:
                    s3.put_object(Bucket=VAULT, Key='cold.bin', Body=b'cold bytes', StorageClass=storage_class)
                except ClientError as error:
                    assert error.response['Error']['Code'] == 'NotImplemented', error.response
                    assert error.response['ResponseMetadata']['HTTPStatusCode'] == 501, error.response
                else:
                    raise AssertionError('S3 accepted the unimplemented storage class ' + storage_class)
            assert 'Contents' not in s3.list_objects_v2(Bucket=VAULT), 'a vault archive or refused write appeared in the bucket'
            assert len(glacier.list_jobs(vaultName=VAULT)['JobList']) == 2
            s3.delete_bucket(Bucket=VAULT)
            assert glacier.describe_vault(vaultName=VAULT)['NumberOfArchives'] == 2

            team.stop()
            team.start()
            glacier = team.client('glacier')
            whole, data = download(glacier, retrieval['jobId'])
            assert data == large and whole['checksum'] == tree_hash(large), 'the archive output changed across a restart'
            assert download(glacier, inventory['jobId'])[1] == inventory_bytes, 'the inventory output changed across a restart'
            assert [j['JobId'] for j in glacier.list_jobs(vaultName=VAULT, completed='true')['JobList']] == [retrieval['jobId'], inventory['jobId']]

            # A deleted archive stays in the job that already copied it, and
            # the vault can be deleted only after an inventory shows it empty.
            for archive in (first['archiveId'], second['archiveId'], second['archiveId']):
                assert glacier.delete_archive(vaultName=VAULT, archiveId=archive)['ResponseMetadata']['HTTPStatusCode'] == 204
            assert download(glacier, retrieval['jobId'])[1] == large
            refused('ResourceNotFoundException', lambda: glacier.initiate_job(vaultName=VAULT, jobParameters={
                'Type': 'archive-retrieval', 'ArchiveId': first['archiveId']}))
            refused('InvalidParameterValueException', lambda: glacier.delete_vault(vaultName=VAULT))
            empty = glacier.initiate_job(vaultName=VAULT, jobParameters={'Type': 'inventory-retrieval'})
            wait_for(glacier, empty['jobId'])
            assert json.loads(download(glacier, empty['jobId'])[1])['ArchiveList'] == []
            glacier.delete_vault(vaultName=VAULT)
            assert glacier.list_vaults()['VaultList'] == []
            refused('ResourceNotFoundException', lambda: glacier.get_job_output(vaultName=VAULT, jobId=retrieval['jobId']))
            glacier.create_vault(vaultName=VAULT)
            assert glacier.list_jobs(vaultName=VAULT)['JobList'] == []
            glacier.delete_vault(vaultName=VAULT)
        finally:
            if team.process is not None:
                team.stop()
    print('Glacier archive upload, both job types, byte-exact whole and ranged download, inventory, denial, Region and S3 '
          'separation, restart and vault cleanup passed.')


if __name__ == '__main__':
    main()
