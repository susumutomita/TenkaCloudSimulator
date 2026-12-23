"""Import HealthOmics reference genomes through boto3 and the real console, across a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it). A FASTA
file is put into the simulator's own S3 bucket and an IAM role that trusts
omics.amazonaws.com may read it. boto3 imports it and reads the stored bytes
and the computed FASTA index; the console panel imports it again, shows a
failed source, shows the index and deletes references. After a restart the
reference is still there, a second team's process sees none of it, and
everything is cleaned up. No AWS account or network.
"""
import json
import os
import re
import tempfile
from urllib.parse import urlsplit

from botocore.config import Config
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team, refused

FASTA = '>chr1 e2e\nACGTACGTAC\nGTACG\n>chrM\nNNNNNNNN\n'
FAI = 'chr1\t15\t10\t10\t11\nchrM\t8\t33\t8\t9\n'
TRUST = json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'omics.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]})
READ = json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::e2e-omics-genomes/*'}]})


def omics_client(team):
    # The official host prefixes (storage-, control-storage-) cannot address loopback.
    return team.client('omics', config=Config(inject_host_prefix=False))


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def select_row(page, table, text):
    page.get_by_role('table', name=table).get_by_role('row').filter(has_text=text).get_by_role('radio').check(force=True)


def browse(pw, team, store, steps):
    with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1', executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
        ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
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
        choose(page, 'Catalog service', 'AWS HealthOmics')
        expect(page.get_by_text('Reference genomes', exact=True)).to_be_visible()
        choose(page, 'Reference store', 'e2e-genomes')
        steps(page)
        assert not errors and not outside, (errors, outside)
        ctx.close()


def main():
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as other_dir, sync_playwright() as pw:
        team, other = Team(directory), Team(other_dir)
        team.start()
        other.start()
        try:
            s3, iam, omics = team.client('s3'), team.client('iam'), omics_client(team)
            s3.create_bucket(Bucket='e2e-omics-genomes')
            s3.put_object(Bucket='e2e-omics-genomes', Key='ref/e2e.fa', Body=FASTA)
            role = iam.create_role(RoleName='e2e-omics-import', AssumeRolePolicyDocument=TRUST)['Role']['Arn']
            iam.put_role_policy(RoleName='e2e-omics-import', PolicyName='read', PolicyDocument=READ)
            store = omics.create_reference_store(name='e2e-genomes')['id']
            job = omics.start_reference_import_job(referenceStoreId=store, roleArn=role,
                                                   sources=[{'sourceFile': 's3://e2e-omics-genomes/ref/e2e.fa', 'name': 'sdk-genome'}])
            assert job['status'] == 'COMPLETED', job
            sdk_ref = omics.get_reference_import_job(referenceStoreId=store, id=job['id'])['sources'][0]['referenceId']
            assert omics.get_reference(referenceStoreId=store, id=sdk_ref, partNumber=1)['payload'].read() == FASTA.encode()
            assert omics.get_reference(referenceStoreId=store, id=sdk_ref, partNumber=1, file='INDEX')['payload'].read() == FAI.encode()

            def import_in_console(page):
                page.get_by_label('Import role ARN').fill(role)
                page.get_by_label('Source file (S3 URI)').fill('s3://e2e-omics-genomes/ref/missing.fa')
                page.get_by_label('Reference name').fill('console-missing')
                page.get_by_role('button', name='Start import', exact=True).click()
                expect(page.get_by_text(re.compile(r'^Import job \d+: FAILED$'))).to_be_visible()
                expect(page.get_by_role('table', name='Import job sources').get_by_text('The source file does not exist.')).to_be_visible()
                page.get_by_label('Source file (S3 URI)').fill('s3://e2e-omics-genomes/ref/e2e.fa')
                page.get_by_label('Reference name').fill('console-genome')
                page.get_by_role('button', name='Start import', exact=True).click()
                expect(page.get_by_text(re.compile(r'^Import job \d+: COMPLETED$'))).to_be_visible()
                expect(page.get_by_role('table', name='Imported references').get_by_text('console-genome')).to_be_visible()
                expect(page.get_by_role('table', name='Import jobs').get_by_role('row')).to_have_count(4)
                select_row(page, 'Imported references', 'console-genome')
                expect(page.get_by_label('FASTA index of console-genome')).to_have_value(FAI)
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                page.set_viewport_size({'width': 1440, 'height': 960})
            browse(pw, team, store, import_in_console)
            refs = omics.list_references(referenceStoreId=store)['references']
            assert sorted(r['name'] for r in refs) == ['console-genome', 'sdk-genome'], refs
            assert len({r['md5'] for r in refs}) == 1
            assert omics_client(other).list_reference_stores()['referenceStores'] == []
            refused('ResourceNotFoundException', lambda: omics_client(other).get_reference_metadata(referenceStoreId=store, id=sdk_ref), 404)
            team.stop()
            team.start()
            omics = omics_client(team)
            assert omics.get_reference_metadata(referenceStoreId=store, id=sdk_ref)['status'] == 'ACTIVE'
            assert omics.get_reference(referenceStoreId=store, id=sdk_ref, partNumber=1)['payload'].read() == FASTA.encode()
            refused('ConflictException', lambda: omics.delete_reference_store(id=store), 409)

            def delete_in_console(page):
                for name in ('console-genome', 'sdk-genome'):
                    select_row(page, 'Imported references', name)
                    page.get_by_role('button', name='Delete reference', exact=True).click()
                    expect(page.get_by_text('Reference deleted', exact=True)).to_be_visible()
                    expect(page.get_by_role('table', name='Imported references').get_by_text(name)).to_have_count(0)
                expect(page.get_by_text('No references in this store', exact=True)).to_be_visible()
            browse(pw, team, store, delete_in_console)
            assert omics.list_references(referenceStoreId=store)['references'] == []
            omics.delete_reference_store(id=store)
            iam = team.client('iam')
            iam.delete_role_policy(RoleName='e2e-omics-import', PolicyName='read')
            iam.delete_role(RoleName='e2e-omics-import')
            s3 = team.client('s3')
            s3.delete_object(Bucket='e2e-omics-genomes', Key='ref/e2e.fa')
            s3.delete_bucket(Bucket='e2e-omics-genomes')
            assert omics.list_reference_stores()['referenceStores'] == []
        finally:
            for t in (team, other):
                if t.process is not None:
                    t.stop()
    print('HealthOmics reference import through boto3 and the console, failed source, FASTA index, restart, '
          'isolation, store deletion guard, console deletion and cleanup passed.')


if __name__ == '__main__':
    main()
