"""Import synthetic DICOM P10 objects into AWS HealthImaging against
dist/tenkacloud-simulator: a data store becoming ACTIVE, an import job that
reads local S3 with its data access role and writes its result files, image
sets read, versioned, searched and deleted, refusals, a participant identity
policy, a restart and the console panel. The DICOM objects are built at run
time and hold only synthetic values. Run by hand; no CI step runs it.
"""
import gzip
import json
import os
import re
import struct
import tempfile
import time
from urllib.parse import urlsplit

from botocore.config import Config
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team, refused

S3 = Config(s3={'addressing_style': 'path'}, request_checksum_calculation='when_required', response_checksum_validation='when_required')
# The official runtime- host prefix cannot address the loopback endpoint.
NO_PREFIX = Config(inject_host_prefix=False)
ROLE = 'arn:aws:iam::000000000000:role/imaging-import'
TRUST = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"medical-imaging.amazonaws.com"}}]}'
POLICY = ('{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::imaging-in"},'
          '{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::imaging-in/*"},'
          '{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::imaging-out/*"}]}')
EXPLICIT, IMPLICIT = '1.2.840.10008.1.2.1', '1.2.840.10008.1.2'
LONG_VRS = {'OB', 'OD', 'OF', 'OL', 'OV', 'OW', 'SQ', 'SV', 'UC', 'UN', 'UR', 'UT', 'UV'}


def element(tag, vr, value, explicit=True):
    if isinstance(value, str):
        value = value.encode() + (b' ' if len(value) % 2 else b'')
    head = struct.pack('<HH', tag >> 16, tag & 0xFFFF)
    if not explicit:
        return head + struct.pack('<I', len(value)) + value
    if vr in LONG_VRS:
        return head + vr.encode() + b'\0\0' + struct.pack('<I', len(value)) + value
    return head + vr.encode() + struct.pack('<H', len(value)) + value


def dicom(study, series, sop, patient='SYN-001', name='SYNTHETIC^ONE', syntax=EXPLICIT):
    """A synthetic DICOM P10 object; every value is made up."""
    explicit = syntax != IMPLICIT
    data = [(0x00080016, 'UI', '1.2.840.10008.5.1.4.1.1.2'), (0x00080018, 'UI', sop), (0x00080020, 'DA', '20260105'),
            (0x00080050, 'SH', 'ACC-1'), (0x00080060, 'CS', 'CT'), (0x00081030, 'LO', 'SYNTHETIC STUDY'),
            (0x00100010, 'PN', name), (0x00100020, 'LO', patient), (0x0020000D, 'UI', study),
            (0x0020000E, 'UI', series), (0x00200011, 'IS', '3'), (0x00280010, 'US', struct.pack('<H', 4)),
            (0x00280011, 'US', struct.pack('<H', 4)), (0x7FE00010, 'OW', bytes(32))]
    meta = element(0x00020010, 'UI', syntax)
    return bytes(128) + b'DICM' + meta + b''.join(element(t, vr, v, explicit) for t, vr, v in data)


def setup(team):
    """Buckets, a data access role and three synthetic objects (one not DICOM)."""
    s3 = team.client('s3', config=S3)
    iam = team.client('iam')
    for bucket in ('imaging-in', 'imaging-out'):
        s3.create_bucket(Bucket=bucket)
    iam.create_role(RoleName='imaging-import', AssumeRolePolicyDocument=TRUST)
    iam.put_role_policy(RoleName='imaging-import', PolicyName='imaging', PolicyDocument=POLICY)
    s3.put_object(Bucket='imaging-in', Key='batch1/a.dcm', Body=dicom('1.2.826.0.1.3680043.1', '1.2.826.0.1.3680043.1.1', '1.2.826.0.1.3680043.1.1.1'))
    s3.put_object(Bucket='imaging-in', Key='batch1/b.dcm', Body=dicom('1.2.826.0.1.3680043.1', '1.2.826.0.1.3680043.1.1', '1.2.826.0.1.3680043.1.1.2', syntax=IMPLICIT))
    s3.put_object(Bucket='imaging-in', Key='batch1/readme.txt', Body=b'not a DICOM object')
    return s3


def fixture_values(team):
    """Run-time inputs of the catalog fixture."""
    setup(team)
    return {'role': ROLE, 'input': 's3://imaging-in/batch1/', 'output': 's3://imaging-out/fixture/'}


def wait_active(sdk, store):
    deadline = time.monotonic() + 30
    while sdk.get_datastore(datastoreId=store)['datastoreProperties']['datastoreStatus'] != 'ACTIVE':
        assert time.monotonic() < deadline, 'the data store did not become ACTIVE'
        time.sleep(0.25)


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            s3 = setup(team)
            sdk = team.client('medical-imaging', config=NO_PREFIX)
            store = sdk.create_datastore(datastoreName='e2e-scans', tags={'team': 'red'})['datastoreId']
            refused('ConflictException', lambda: sdk.start_dicom_import_job(datastoreId=store, dataAccessRoleArn=ROLE,
                    inputS3Uri='s3://imaging-in/batch1/', outputS3Uri='s3://imaging-out/jobs/'), 409)
            wait_active(sdk, store)

            started = sdk.start_dicom_import_job(datastoreId=store, jobName='batch-1', dataAccessRoleArn=ROLE, clientToken='batch-1',
                                                 inputS3Uri='s3://imaging-in/batch1/', outputS3Uri='s3://imaging-out/jobs/')
            assert started['jobStatus'] == 'SUBMITTED'
            job = sdk.get_dicom_import_job(datastoreId=store, jobId=started['jobId'])['jobProperties']
            assert job['jobStatus'] == 'COMPLETED' and job['jobName'] == 'batch-1', job
            again = sdk.start_dicom_import_job(datastoreId=store, jobName='batch-1', dataAccessRoleArn=ROLE, clientToken='batch-1',
                                               inputS3Uri='s3://imaging-in/batch1/', outputS3Uri='s3://imaging-out/jobs/')
            assert again['jobId'] == started['jobId'], 'a retry with the same token answers the first job'
            prefix = f"jobs/{store}-DicomImport-{started['jobId']}/"
            manifest = json.loads(s3.get_object(Bucket='imaging-out', Key=prefix + 'job-output-manifest.json')['Body'].read())['jobSummary']
            assert manifest['numberOfImportedFiles'] == 2 and manifest['numberOfFilesWithCustomerError'] == 1 and manifest['numberOfGeneratedImageSets'] == 1, manifest
            failure = s3.get_object(Bucket='imaging-out', Key=prefix + 'FAILURE/failure.ndjson')['Body'].read().decode()
            assert 'batch1/readme.txt' in failure, failure

            sets = sdk.search_image_sets(datastoreId=store)['imageSetsMetadataSummaries']
            assert len(sets) == 1 and sets[0]['DICOMTags']['DICOMPatientId'] == 'SYN-001' and sets[0]['isPrimary'], sets
            image_set = sets[0]['imageSetId']
            got = sdk.get_image_set(datastoreId=store, imageSetId=image_set)
            assert got['versionId'] == '1' and got['imageSetState'] == 'ACTIVE' and got['imageSetWorkflowStatus'] == 'IMPORTED', got
            blob = sdk.get_image_set_metadata(datastoreId=store, imageSetId=image_set)
            assert blob['contentEncoding'] == 'gzip'
            metadata = json.loads(gzip.decompress(blob['imageSetMetadataBlob'].read()))
            instances = metadata['Study']['Series']['1.2.826.0.1.3680043.1.1']['Instances']
            assert metadata['Patient']['DICOM']['PatientName'] == 'SYNTHETIC^ONE' and len(instances) == 2, metadata

            # A new version renames the patient; a stale version is refused; a revert brings the name back.
            updated = sdk.update_image_set_metadata(datastoreId=store, imageSetId=image_set, latestVersionId='1',
                updateImageSetMetadataUpdates={'DICOMUpdates': {'updatableAttributes': b'{"SchemaVersion":1.1,"Patient":{"DICOM":{"PatientName":"RENAMED^ONE"}}}'}})
            assert updated['latestVersionId'] == '2' and updated['imageSetState'] == 'LOCKED'
            refused('ConflictException', lambda: sdk.update_image_set_metadata(datastoreId=store, imageSetId=image_set, latestVersionId='1',
                    updateImageSetMetadataUpdates={'revertToVersionId': '1'}), 409)
            assert [v['versionId'] for v in sdk.list_image_set_versions(datastoreId=store, imageSetId=image_set)['imageSetPropertiesList']] == ['2', '1']
            renamed = json.loads(gzip.decompress(sdk.get_image_set_metadata(datastoreId=store, imageSetId=image_set)['imageSetMetadataBlob'].read()))
            assert renamed['Patient']['DICOM']['PatientName'] == 'RENAMED^ONE'
            sdk.update_image_set_metadata(datastoreId=store, imageSetId=image_set, latestVersionId='2', updateImageSetMetadataUpdates={'revertToVersionId': '1'})
            reverted = json.loads(gzip.decompress(sdk.get_image_set_metadata(datastoreId=store, imageSetId=image_set)['imageSetMetadataBlob'].read()))
            assert reverted['Patient']['DICOM']['PatientName'] == 'SYNTHETIC^ONE'

            # A second import of the same series with another patient becomes a non-primary image set.
            s3.put_object(Bucket='imaging-in', Key='batch2/c.dcm', Body=dicom('1.2.826.0.1.3680043.1', '1.2.826.0.1.3680043.1.1',
                                                                             '1.2.826.0.1.3680043.1.1.3', patient='SYN-002'))
            sdk.start_dicom_import_job(datastoreId=store, dataAccessRoleArn=ROLE, inputS3Uri='s3://imaging-in/batch2/', outputS3Uri='s3://imaging-out/jobs/')
            secondary = sdk.search_image_sets(datastoreId=store, searchCriteria={'filters': [{'operator': 'EQUAL', 'values': [{'isPrimary': False}]}]})
            assert [s['DICOMTags']['DICOMPatientId'] for s in secondary['imageSetsMetadataSummaries']] == ['SYN-002'], secondary

            # Refusals change nothing.
            refused('UnknownOperationException', lambda: sdk.get_image_frame(datastoreId=store, imageSetId=image_set, imageFrameInformation={'imageFrameId': 'a' * 32}), 501)
            refused('ValidationException', lambda: team.client('medical-imaging', region='ap-northeast-1', config=NO_PREFIX).list_datastores(), 400)
            refused('ConflictException', lambda: sdk.delete_datastore(datastoreId=store), 409)

            # A participant identity policy is evaluated before any change.
            team.control('PUT', '/_simulator/v1/iam/principals/imaging-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['medical-imaging:Get*', 'medical-imaging:List*', 'medical-imaging:SearchImageSets'], 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'medical-imaging:DeleteImageSet', 'Resource': '*'}]})
            reader = team.client('medical-imaging', config=NO_PREFIX,
                                 token=team.control('POST', '/_simulator/v1/access', {'Principal': 'imaging-reader'})['AccessToken'])
            assert reader.get_image_set(datastoreId=store, imageSetId=image_set)['versionId'] == '3'
            refused('AccessDeniedException', lambda: reader.delete_image_set(datastoreId=store, imageSetId=image_set), 403)
            refused('AccessDeniedException', lambda: reader.start_dicom_import_job(datastoreId=store, dataAccessRoleArn=ROLE,
                    inputS3Uri='s3://imaging-in/batch1/', outputS3Uri='s3://imaging-out/jobs/'), 403)
            assert len(sdk.search_image_sets(datastoreId=store)['imageSetsMetadataSummaries']) == 2

            # State survives a restart.
            team.stop()
            team.start()
            sdk = team.client('medical-imaging', config=NO_PREFIX)
            assert sdk.get_image_set(datastoreId=store, imageSetId=image_set)['versionId'] == '3'

            # The console panel lists the data store's image sets and deletes one.
            with pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                for viewport in ({'width': 1440, 'height': 960}, {'width': 390, 'height': 844}):
                    ctx = browser.new_context(service_workers='block', viewport=viewport)
                    outside, errors = [], []

                    def guard(route):
                        parts = urlsplit(route.request.url)
                        if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
                            route.continue_()
                        else:
                            outside.append(parts.hostname)
                            route.abort()
                    ctx.route('**/*', guard)
                    assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
                    page = ctx.new_page()
                    page.on('pageerror', lambda error: errors.append(str(error)))
                    page.goto(team.endpoint + '/_simulator/console/#/catalog')
                    page.get_by_role('button', name=re.compile('^Catalog service')).click()
                    page.get_by_role('option', name=re.compile('^AWS HealthImaging')).click()
                    panel = page.locator('div').filter(has=page.get_by_role('heading', name='Image sets', exact=True)).filter(
                        has=page.get_by_role('button', name='Load image sets', exact=True)).last
                    panel.get_by_role('button', name=re.compile('^Data store')).click()
                    page.get_by_role('option', name=re.compile('^e2e-scans')).click()
                    panel.get_by_role('button', name='Load image sets', exact=True).click()
                    row = panel.get_by_role('row').filter(has_text=image_set)
                    expect(row).to_contain_text('SYN-001')
                    if viewport['width'] == 390:
                        secondary_id = secondary['imageSetsMetadataSummaries'][0]['imageSetId']
                        panel.get_by_role('row').filter(has_text=secondary_id).get_by_role('radio').check()
                        panel.get_by_role('button', name='Delete image set').click()
                        expect(panel.get_by_text('Image set deleted')).to_be_visible()
                        expect(panel.get_by_role('row').filter(has_text=secondary_id)).to_have_count(0)
                    assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                    assert not outside and not errors, (outside, errors)
                    ctx.close()

            # Cleanup through the API.
            sdk.delete_image_set(datastoreId=store, imageSetId=image_set)
            assert sdk.search_image_sets(datastoreId=store)['imageSetsMetadataSummaries'] == []
            assert sdk.delete_datastore(datastoreId=store)['datastoreStatus'] == 'DELETING'
            assert sdk.list_datastores()['datastoreSummaries'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('AWS HealthImaging data store, DICOM import, image set versions, search, refusals, participant policy, restart and console panel passed.')


if __name__ == '__main__':
    main()
