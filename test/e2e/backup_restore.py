"""Drive AWS Backup of a Timestream table through boto3 and the real console, across a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it). The backup
copies the table's records into a recovery point, the source table is then
deleted, and the restore writes the copy into a new table. A second team's
process sees none of it.
"""
import os
import re
import tempfile
import time
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team, refused
from scalar_reference import Reference

ROLE = 'arn:aws:iam::000000000000:role/backup'


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def records(count):
    now = str(time.time_ns() // 1_000_000)
    return [{'Dimensions': [{'Name': 'host', 'Value': f'h{i}'}], 'MeasureName': 'cpu', 'MeasureValue': str(i),
             'MeasureValueType': 'BIGINT', 'Time': now} for i in range(count)]


def count_rows(query, database, table):
    return len(query.query(QueryString=f'SELECT time FROM {database}.{table}')['Rows'])


def main():
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as other_dir, sync_playwright() as pw:
        team, other = Team(directory), Team(other_dir)
        team.start()
        other.start()
        try:
            backup, write = team.client('backup'), team.client('timestream-write')
            write.create_database(DatabaseName='metrics')
            write.create_table(DatabaseName='metrics', TableName='cpu', Tags=[{'Key': 'team', 'Value': 'blue'}])
            write.write_records(DatabaseName='metrics', TableName='cpu', Records=records(3))
            table = write.describe_table(DatabaseName='metrics', TableName='cpu')['Table']['Arn']
            backup.create_backup_vault(BackupVaultName='vault-a')
            plan = backup.create_backup_plan(BackupPlan={'BackupPlanName': 'nightly', 'Rules': [{'RuleName': 'daily', 'TargetBackupVaultName': 'vault-a'}]})
            backup.create_backup_selection(BackupPlanId=plan['BackupPlanId'], BackupSelection={'SelectionName': 'tables', 'IamRoleArn': ROLE, 'Resources': [table]})
            job = backup.start_backup_job(BackupVaultName='vault-a', ResourceArn=table, IamRoleArn=ROLE, Lifecycle={'DeleteAfterDays': 30})
            point = job['RecoveryPointArn']
            assert backup.describe_backup_job(BackupJobId=job['BackupJobId'])['State'] == 'COMPLETED'
            # The source changes and disappears; the recovery point keeps its copy.
            write.delete_table(DatabaseName='metrics', TableName='cpu')
            refused('InvalidRequestException', lambda: backup.delete_backup_vault(BackupVaultName='vault-a'), 400)
            # The other team's process shares nothing.
            assert other.client('backup').list_backup_vaults()['BackupVaultList'] == []
            refused('ResourceNotFoundException', lambda: other.client('backup').describe_recovery_point(BackupVaultName='vault-a', RecoveryPointArn=point), 400)
            team.stop()
            team.start()
            backup, write, query = team.client('backup'), team.client('timestream-write'), team.client('timestream-query')
            assert backup.describe_recovery_point(BackupVaultName='vault-a', RecoveryPointArn=point)['Status'] == 'AVAILABLE'
            restored = backup.start_restore_job(RecoveryPointArn=point, IamRoleArn=ROLE, CopySourceTagsToRestoredResource=True,
                                                Metadata={'DatabaseName': 'metrics', 'TableName': 'cpu_sdk'})
            described = backup.describe_restore_job(RestoreJobId=restored['RestoreJobId'])
            assert described['Status'] == 'COMPLETED', described
            assert count_rows(query, 'metrics', 'cpu_sdk') == 3
            with Reference(team, pw) as reference:
                [seen] = reference.rest('backup', 'ListRecoveryPointsByBackupVault', 'GET', '/backup-vaults/{backupVaultName}/recovery-points',
                                        {'backupVaultName': 'vault-a'})['RecoveryPoints']
                assert (seen['RecoveryPointArn'], seen['Status'], seen['ResourceArn']) == (point, 'COMPLETED', table), seen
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
                choose(page, 'Catalog service', 'AWS Backup')
                expect(page.get_by_text(point, exact=True)).to_be_visible()
                # The generic vault table lists the vault through the native ListBackupVaults.
                expect(page.get_by_role('table', name='Backup vaults').get_by_text('vault-a', exact=True)).to_be_visible()
                # Restore from the console into a second table.
                page.get_by_role('row').filter(has_text=point).get_by_role('button', name='Restore', exact=True).click()
                dialog = page.get_by_role('dialog')
                dialog.get_by_label('Destination database').fill('metrics')
                dialog.get_by_label('New table name').fill('cpu_console')
                dialog.get_by_role('button', name='Restore', exact=True).click()
                expect(page.get_by_text('Restored into ').first).to_be_visible()
                assert count_rows(query, 'metrics', 'cpu_console') == 3
                # A second restore into the same table fails and changes nothing.
                page.get_by_role('row').filter(has_text=point).get_by_role('button', name='Restore', exact=True).click()
                dialog.get_by_label('Destination database').fill('metrics')
                dialog.get_by_label('New table name').fill('cpu_console')
                dialog.get_by_role('button', name='Restore', exact=True).click()
                expect(page.get_by_text('Restore failed: ').first).to_be_visible()
                assert len(backup.list_restore_jobs(ByStatus='FAILED')['RestoreJobs']) == 1
                # Back up the restored table from the console.
                page.get_by_label('Table ARN').fill(described['CreatedResourceArn'])
                page.get_by_label('IAM role ARN').fill(ROLE)
                page.get_by_role('button', name='Start backup', exact=True).click()
                expect(page.get_by_text('Backup completed: ').first).to_be_visible()
                assert len(backup.list_recovery_points_by_backup_vault(BackupVaultName='vault-a')['RecoveryPoints']) == 2
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                # Deleting a recovery point from the console keeps the restored tables.
                page.set_viewport_size({'width': 1440, 'height': 960})
                page.get_by_role('row').filter(has_text=point).get_by_role('button', name='Delete', exact=True).click()
                page.get_by_role('dialog').get_by_role('button', name='Delete', exact=True).click()
                expect(page.get_by_text('Recovery point deleted.').first).to_be_visible()
                assert count_rows(query, 'metrics', 'cpu_sdk') == 3
                assert not errors and not outside, (errors, outside)
                ctx.close()
            for p in backup.list_recovery_points_by_backup_vault(BackupVaultName='vault-a')['RecoveryPoints']:
                backup.delete_recovery_point(BackupVaultName='vault-a', RecoveryPointArn=p['RecoveryPointArn'])
            for s in backup.list_backup_selections(BackupPlanId=plan['BackupPlanId'])['BackupSelectionsList']:
                backup.delete_backup_selection(BackupPlanId=plan['BackupPlanId'], SelectionId=s['SelectionId'])
            backup.delete_backup_plan(BackupPlanId=plan['BackupPlanId'])
            backup.delete_backup_vault(BackupVaultName='vault-a')
            for name in ('cpu_sdk', 'cpu_console'):
                write.delete_table(DatabaseName='metrics', TableName=name)
            write.delete_database(DatabaseName='metrics')
            assert backup.list_backup_vaults()['BackupVaultList'] == [] and backup.list_backup_plans()['BackupPlansList'] == []
        finally:
            for t in (team, other):
                if t.process is not None:
                    t.stop()
    print('Timestream backup, restart, SDK and console restores, failed restore without change, console backup and deletion, isolation and cleanup passed.')


if __name__ == '__main__':
    main()
