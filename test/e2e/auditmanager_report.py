"""Run an AWS Audit Manager audit through the real binary: custom control, custom framework,
assessment, manual evidence (text and a local S3 object), report selection, a JSON report read
back from S3, a participant identity, a restart and a second team.

Run by hand: it is not part of test/e2e/check.py or CI.
"""
import json
import tempfile

from botocore.config import Config
from aws_catalog import Team, refused

S3 = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required',
            s3={'addressing_style': 'path'})
MANUAL = [{'sourceName': 'Interview', 'sourceSetUpOption': 'Procedural_Controls_Mapping', 'sourceType': 'MANUAL'}]


def main():
    with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
        team, other = Team(a), Team(b)
        team.start()
        other.start()
        try:
            am, s3 = team.client('auditmanager'), team.client('s3', config=S3)
            s3.create_bucket(Bucket='audit-reports')
            s3.put_object(Bucket='audit-reports', Key='evidence/org-chart.txt', Body=b'CISO -> Security team')
            mfa = am.create_control(name='Root MFA', description='The root user has MFA', testingInformation='Check the root user',
                                    controlMappingSources=MANUAL)['control']['id']
            org = am.create_control(name='Org chart', controlMappingSources=MANUAL)['control']['id']
            framework = am.create_assessment_framework(name='House rules', complianceType='Internal', controlSets=[
                {'name': 'Access', 'controls': [{'id': mfa}]}, {'name': 'People', 'controls': [{'id': org}]}],
                tags={'team': 'a'})['framework']
            assert framework['type'] == 'Custom' and [s['name'] for s in framework['controlSets']] == ['Access', 'People']
            assert [f['id'] for f in am.list_assessment_frameworks(frameworkType='Custom')['frameworkMetadataList']] == [framework['id']]
            assert am.list_assessment_frameworks(frameworkType='Standard')['frameworkMetadataList'] == []
            assessment = am.create_assessment(name='Q4 audit', frameworkId=framework['id'],
                assessmentReportsDestination={'destinationType': 'S3', 'destination': 's3://audit-reports/reports'},
                scope={'awsAccounts': [{'id': '000000000000'}]},
                roles=[{'roleType': 'PROCESS_OWNER', 'roleArn': 'arn:aws:iam::000000000000:role/auditor'}])['assessment']
            aid = assessment['metadata']['id']
            assert assessment['metadata']['status'] == 'ACTIVE' and assessment['framework']['controlSets'][0]['id'] == 'Access'
            assert am.batch_import_evidence_to_assessment_control(assessmentId=aid, controlSetId='Access', controlId=mfa, manualEvidence=[
                {'textResponse': 'MFA is enforced for the root user.'}, {'textResponse': 'Not for the report.'}])['errors'] == []
            am.batch_import_evidence_to_assessment_control(assessmentId=aid, controlSetId='People', controlId=org, manualEvidence=[
                {'s3ResourcePath': 's3://audit-reports/evidence/org-chart.txt'}])
            refused('ValidationException', lambda: am.batch_import_evidence_to_assessment_control(assessmentId=aid, controlSetId='People',
                controlId=org, manualEvidence=[{'s3ResourcePath': 's3://audit-reports/evidence/missing.txt'}]), 400)
            refused('ValidationException', lambda: am.batch_import_evidence_to_assessment_control(assessmentId=aid, controlSetId='People',
                controlId=org, manualEvidence=[{'evidenceFileName': 'chart.pdf'}]), 400)
            refused('ValidationException', lambda: am.create_assessment_report(assessmentId=aid, name='too-early'), 400)

            # The selection follows the AWS SDK code example: folders named by date, evidence chosen by ID.
            folders = am.get_evidence_folders_by_assessment(assessmentId=aid, maxResults=1000)['evidenceFolders']
            assert len(folders) == 2 and len({f['name'] for f in folders}) == 1 and all(f['evidenceByTypeManualCount'] == f['totalEvidence'] for f in folders)
            access = next(f for f in folders if f['controlSetId'] == 'Access')
            people = next(f for f in folders if f['controlSetId'] == 'People')
            evidence = am.get_evidence_by_evidence_folder(assessmentId=aid, controlSetId=access['id'], evidenceFolderId=access['id'], maxResults=1000)['evidence']
            assert [e['resourcesIncluded'][0]['value'] for e in evidence] == ['MFA is enforced for the root user.', 'Not for the report.']
            assert all(e['dataSource'] == 'Manual' and e['assessmentReportSelection'] == 'No' for e in evidence)
            assert am.batch_associate_assessment_report_evidence(assessmentId=aid, evidenceFolderId=access['id'],
                                                                 evidenceIds=[evidence[0]['id']])['evidenceIds'] == [evidence[0]['id']]
            am.associate_assessment_report_evidence_folder(assessmentId=aid, evidenceFolderId=people['id'])
            got = am.get_assessment(assessmentId=aid)['assessment']['framework']['controlSets']
            assert [(c['evidenceCount'], c['assessmentReportEvidenceCount']) for s in got for c in s['controls']] == [(2, 1), (1, 1)]

            report = am.create_assessment_report(assessmentId=aid, name='q4-report', description='For the auditor')['assessmentReport']
            assert report['status'] == 'COMPLETE' and am.list_assessment_reports(maxResults=1)['assessmentReports'][0]['id'] == report['id']
            key = f"reports/auditmanager/{aid}/q4-report-{report['id']}.json"

            def verify(client_am, client_s3):
                body = json.loads(client_s3.get_object(Bucket='audit-reports', Key=key)['Body'].read())
                assert body['report']['name'] == 'q4-report' and body['report']['assessmentReportSelection'] == 2, body['report']
                assert body['assessment']['name'] == 'Q4 audit' and body['assessment']['frameworkName'] == 'House rules', body['assessment']
                texts = [e.get('textResponse') or e.get('s3ResourcePath') for s in body['controlSets'] for c in s['controls']
                         for f in c['evidenceFolders'] for e in f['evidence']]
                assert texts == ['MFA is enforced for the root user.', 's3://audit-reports/evidence/org-chart.txt'], texts
                assert body['controlSets'][0]['controls'][0]['testingInformation'] == 'Check the root user'
                assert 'Not for the report.' not in json.dumps(body)
                listed = client_am.list_assessment_reports()['assessmentReports']
                assert [(r['id'], r['status'], r['assessmentName']) for r in listed] == [(report['id'], 'COMPLETE', 'Q4 audit')]
                assert client_am.get_evidence(assessmentId=aid, controlSetId='Access', evidenceFolderId=access['id'],
                                              evidenceId=evidence[0]['id'])['evidence']['assessmentReportSelection'] == 'Yes'
            verify(am, s3)
            refused('UnknownOperationException', lambda: am.get_assessment_report_url(assessmentId=aid, assessmentReportId=report['id']), 501)
            refused('UnknownOperationException', lambda: am.get_account_status(), 501)

            # A participant may read this assessment only; denial comes before any disclosure, and
            # publishing needs the caller's own s3:PutObject.
            arn = assessment['arn']
            team.control('PUT', '/_simulator/v1/iam/principals/auditor/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['auditmanager:GetAssessment', 'auditmanager:CreateAssessmentReport'], 'Resource': arn}]})
            auditor = team.client('auditmanager', team.control('POST', '/_simulator/v1/access', {'Principal': 'auditor'})['AccessToken'])
            assert auditor.get_assessment(assessmentId=aid)['assessment']['metadata']['name'] == 'Q4 audit'
            refused('AccessDeniedException', lambda: auditor.delete_assessment(assessmentId=aid), 403)
            refused('AccessDeniedException', lambda: auditor.get_assessment(assessmentId='00000000-0000-4000-8000-000000000000'), 403)
            refused('AccessDeniedException', lambda: auditor.create_assessment_report(assessmentId=aid, name='denied'), 403)
            assert len(am.list_assessment_reports()['assessmentReports']) == 1

            # A report whose bucket does not exist is recorded as FAILED.
            am.update_assessment(assessmentId=aid, scope={'awsAccounts': [{'id': '000000000000'}]},
                                 assessmentReportsDestination={'destinationType': 'S3', 'destination': 's3://no-such-bucket'})
            failed = am.create_assessment_report(assessmentId=aid, name='nowhere')['assessmentReport']
            assert failed['status'] == 'FAILED'
            am.delete_assessment_report(assessmentId=aid, assessmentReportId=failed['id'])
            # Inactive is irreversible and read-only.
            done = am.update_assessment_status(assessmentId=aid, status='INACTIVE')['assessment']
            assert done['metadata']['status'] == 'INACTIVE' and {c['status'] for s in done['framework']['controlSets'] for c in s['controls']} == {'REVIEWED'}
            refused('ValidationException', lambda: am.update_assessment_status(assessmentId=aid, status='ACTIVE'), 400)
            refused('ValidationException', lambda: am.batch_import_evidence_to_assessment_control(assessmentId=aid, controlSetId='Access',
                controlId=mfa, manualEvidence=[{'textResponse': 'late'}]), 400)

            team.stop()
            team.start()
            am, s3 = team.client('auditmanager'), team.client('s3', config=S3)
            verify(am, s3)
            assert am.get_assessment(assessmentId=aid)['assessment']['metadata']['status'] == 'INACTIVE'
            assert am.get_assessment_framework(frameworkId=framework['id'])['framework']['tags'] == {'team': 'a'}
            # Another Region and the other team see none of it.
            assert team.client('auditmanager', region='ap-northeast-1').list_assessments()['assessmentMetadata'] == []
            refused('ResourceNotFoundException', lambda: team.client('auditmanager', region='ap-northeast-1').get_assessment(assessmentId=aid), 404)
            refused('ResourceNotFoundException', lambda: other.client('auditmanager').get_assessment(assessmentId=aid), 404)
            assert other.client('auditmanager').list_assessment_reports()['assessmentReports'] == []

            # Cleanup: deleting a control removes it from the framework; the published report stays in the bucket.
            am.delete_control(controlId=org)
            assert [len(s['controls']) for s in am.get_assessment_framework(frameworkId=framework['id'])['framework']['controlSets']] == [1, 0]
            am.delete_assessment(assessmentId=aid)
            am.delete_assessment_framework(frameworkId=framework['id'])
            am.delete_control(controlId=mfa)
            assert am.list_assessments()['assessmentMetadata'] == [] and am.list_assessment_reports()['assessmentReports'] == []
            assert am.list_controls(controlType='Custom')['controlMetadataList'] == []
            assert s3.get_object(Bucket='audit-reports', Key=key)['ContentLength'] > 0
        finally:
            for t in (team, other):
                if t.process:
                    t.stop()
    print('Control, framework, assessment, text and S3 manual evidence, report selection, JSON report in S3, a FAILED report, '
          'participant denial, inactive status, restart, Region and team isolation and cleanup passed.')


if __name__ == '__main__':
    main()
