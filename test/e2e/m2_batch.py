"""Deploy an AWS Mainframe Modernization application and run its COBOL batch jobs with boto3.

Two teams own separate processes, databases and token authorities. The script
stores JCL, COBOL and data in the local S3, creates and deploys an application,
imports a data set, runs a job of three steps (IDCAMS, SORT, a COBOL program)
and checks its status, its SYSOUT in CloudWatch Logs and the exported bytes. It
cancels an endless job, stops the simulator while another one runs, and checks a
program outside the subset, a participant's permissions, the other team and the
deletion of all data.
"""
import json
import tempfile
import time

from aws_catalog import Team, refused
from m2_environments import network

BUCKET = 'payroll-sources'
COBOL = '''
       IDENTIFICATION DIVISION.
       PROGRAM-ID. PAYROLL.
       ENVIRONMENT DIVISION.
       INPUT-OUTPUT SECTION.
       FILE-CONTROL.
           SELECT HOURS-FILE ASSIGN TO HOURS.
           SELECT PAY-FILE ASSIGN TO PAYOUT.
       DATA DIVISION.
       FILE SECTION.
       FD  HOURS-FILE.
           COPY HOURS.
       FD  PAY-FILE.
       01  PAY-RECORD.
           05  PR-EMPLOYEE        PIC X(6).
           05  PR-GROSS           PIC S9(7)V99 COMP-3.
       WORKING-STORAGE SECTION.
       01  WS-SWITCH              PIC X VALUE "N".
           88  AT-THE-END         VALUE "Y".
       01  WS-TOTAL               PIC 9(7)V99 VALUE ZERO.
       01  WS-EDITED              PIC $$,$$$,$$9.99.
       PROCEDURE DIVISION.
       0000-MAIN.
           OPEN INPUT HOURS-FILE OUTPUT PAY-FILE
           PERFORM UNTIL AT-THE-END
               READ HOURS-FILE
                   AT END SET AT-THE-END TO TRUE
                   NOT AT END PERFORM 1000-PAY
               END-READ
           END-PERFORM
           CLOSE HOURS-FILE PAY-FILE
           MOVE WS-TOTAL TO WS-EDITED
           DISPLAY "TOTAL " WS-EDITED
           MOVE 4 TO RETURN-CODE
           STOP RUN.
       1000-PAY.
           MOVE HR-EMPLOYEE TO PR-EMPLOYEE
           COMPUTE PR-GROSS ROUNDED = HR-HOURS * HR-RATE
           ADD PR-GROSS TO WS-TOTAL
           WRITE PAY-RECORD.
'''
COPYBOOK = '''       01  HOURS-RECORD.
           05  HR-EMPLOYEE        PIC X(6).
           05  HR-HOURS           PIC 9(3)V9.
           05  HR-RATE            PIC 9(3)V99.
'''
# Numbers of 18 digits make this loop slow enough to be seen running before it reaches the work limit.
ENDLESS = '''
       IDENTIFICATION DIVISION.
       PROGRAM-ID. ENDLESS.
       DATA DIVISION.
       WORKING-STORAGE SECTION.
       01  WS-BIG                 PIC 9(18) VALUE 123456789012345678.
       PROCEDURE DIVISION.
       AGAIN.
           COMPUTE WS-BIG = WS-BIG + WS-BIG + WS-BIG - WS-BIG - WS-BIG
           GO TO AGAIN.
'''
PAYJOB = '''//PAYJOB   JOB (ACCT),'PAYROLL',CLASS=A
//CLEAN    EXEC PGM=IDCAMS
//SYSPRINT DD SYSOUT=*
//SYSIN    DD *
  DELETE DEMO.PAY
  SET MAXCC = 0
/*
//SORT     EXEC PGM=SORT
//SORTIN   DD DSN=&HLQ..HOURS,DISP=SHR
//SORTOUT  DD DSN=&&SORTED,DISP=(NEW,PASS)
//SYSOUT   DD SYSOUT=*
//SYSIN    DD *
  SORT FIELDS=(1,6,CH,A)
/*
//PAY      EXEC PGM=PAYROLL,COND=(0,NE)
//HOURS    DD DSN=&&SORTED,DISP=(OLD,DELETE)
//PAYOUT   DD DSN=&HLQ..PAY,DISP=(NEW,CATLG,DELETE),
//            DCB=(RECFM=FB,LRECL=11)
//SYSOUT   DD SYSOUT=*
'''
OBJECTS = {'v1/jcl/payjob.jcl': PAYJOB, 'v1/jcl/endless.jcl': '//ENDLESS  JOB CLASS=A\n//RUN      EXEC PGM=ENDLESS\n',
           'v1/cobol/payroll.cbl': COBOL, 'v1/cobol/endless.cbl': ENDLESS, 'v1/cobol/hours.cpy': COPYBOOK,
           'bad/jcl/payjob.jcl': PAYJOB, 'bad/cobol/payroll.cbl': COBOL.replace('           STOP RUN.', '           CALL "NOTIFY".\n           STOP RUN.'), 'bad/cobol/hours.cpy': COPYBOOK,
           'data/hours': 'E00002045002000' 'E00001040001050'}


def definition(folder):
    return {'content': json.dumps({'template-version': '2.0', 'source-locations': [
        {'source-id': 's3-source', 'source-type': 's3', 'properties': {'s3-bucket': BUCKET, 's3-key-prefix': folder}}],
        'definition': {'batch-settings': {'initiators': [{'classes': ['A'], 'description': 'initiator'}],
                                          'jcl-file-location': '${s3-source}/jcl', 'program-path': '${s3-source}/cobol'}}})}


def ended(m2, app, job):
    expires = time.monotonic() + 60
    while (execution := m2.get_batch_job_execution(applicationId=app, executionId=job))['status'] in ('Submitting', 'Running'):
        assert time.monotonic() < expires, execution
        time.sleep(0.2)
    return execution


def submit(m2, app, name, **parameters):
    return m2.start_batch_job(applicationId=app, batchJobIdentifier={'fileBatchJobIdentifier': {'fileName': name}}, jobParams=parameters)['executionId']


def running(m2, app, job, before=None):
    """Wait until the job began to run, at another time than before: a restart leaves it Running until it begins again."""
    expires = time.monotonic() + 30
    while (execution := m2.get_batch_job_execution(applicationId=app, executionId=job))['status'] != 'Running' or execution['startTime'] == before:
        assert time.monotonic() < expires and execution['status'] in ('Submitting', 'Running'), execution
        time.sleep(0.02)
    return execution['startTime']


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-m2-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-m2-b-') as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            m2, s3, logs = (team.client(name) for name in ('m2', 's3', 'logs'))
            net = network(team)
            env = m2.create_environment(name='batch', engineType='microfocus', engineVersion='8.0.6', instanceType='M2.m5.large',
                                        subnetIds=net['subnets'], securityGroupIds=[net['group']])['environmentId']
            s3.create_bucket(Bucket=BUCKET)
            for key, body in OBJECTS.items():
                s3.put_object(Bucket=BUCKET, Key=key, Body=body.encode())

            # A program outside the subset is refused by name, before a version exists.
            try:
                m2.create_application(name='bad', engineType='microfocus', definition=definition('bad'))
                raise AssertionError('the simulator took a CALL statement')
            except m2.exceptions.ValidationException as error:
                assert 'PAYROLL' in str(error) and 'CALL' in str(error), error
            app = m2.create_application(name='payroll', engineType='microfocus', definition=definition('v1'))['applicationId']
            refused('ConflictException', lambda: m2.start_application(applicationId=app), 409)
            m2.create_deployment(applicationId=app, applicationVersion=1, environmentId=env)
            m2.create_data_set_import_task(applicationId=app, importConfig={'dataSets': [{
                'dataSet': {'datasetName': 'DEMO.HOURS', 'datasetOrg': {'ps': {'format': 'FB', 'encoding': 'A'}}, 'recordLength': {'min': 15, 'max': 15}},
                'externalLocation': {'s3Location': f's3://{BUCKET}/data/hours'}}]})
            m2.start_application(applicationId=app)
            job = submit(m2, app, 'payjob.jcl', HLQ='DEMO')
            execution = ended(m2, app, job)
            group = m2.get_application(applicationId=app)['logGroups'][0]['logGroupName']
            lines = [e['message'] for e in logs.get_log_events(logGroupName=group, logStreamName='PAYJOB/' + job, startFromHead=True)['events']]
            assert execution['status'] == 'Succeeded With Warning' and execution['returnCode'] == '4', (execution, lines)
            assert 'TOTAL     $1,320.00' in lines, lines
            m2.create_data_set_export_task(applicationId=app, exportConfig={'dataSets': [
                {'datasetName': 'DEMO.PAY', 'externalLocation': {'s3Location': f's3://{BUCKET}/out/pay'}}]})
            # 40.0 hours at 10.50 and 45.0 hours at 20.00, as packed decimal numbers.
            assert s3.get_object(Bucket=BUCKET, Key='out/pay')['Body'].read() == b'E00001\x00\x00\x42\x00\x0cE00002\x00\x00\x90\x00\x0c'

            # A running job is cancelled, and one that the simulator stopped in runs again.
            endless = submit(m2, app, 'endless.jcl')
            running(m2, app, endless)
            m2.cancel_batch_job_execution(applicationId=app, executionId=endless)
            assert ended(m2, app, endless)['status'] == 'Cancelled'
            again = submit(m2, app, 'endless.jcl')
            running(m2, app, again)
            team.stop()
            team.start()
            m2, s3 = team.client('m2'), team.client('s3')
            execution = ended(m2, app, again)
            assert execution['status'] == 'Failed' and 'S322' in execution['statusReason'], execution
            # It does not run a third time.
            twice, began = submit(m2, app, 'endless.jcl'), None
            for _ in range(2):
                began = running(m2, app, twice, began)
                team.stop()
                team.start()
                m2, s3 = team.client('m2'), team.client('s3')
            execution = ended(m2, app, twice)
            assert execution['status'] == 'Failed' and 'began 2 times' in execution['statusReason'], execution
            assert m2.get_data_set_details(applicationId=app, dataSetName='DEMO.PAY')['fileSize'] == 22
            assert [e['executionId'] for e in m2.list_batch_job_executions(applicationId=app)['batchJobExecutions']] == [twice, again, endless, job]

            # A participant without the permissions neither runs a job nor uses the S3 access of the application.
            team.control('PUT', '/_simulator/v1/iam/principals/reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['m2:Get*', 'm2:List*', 'm2:CreateApplication', 'm2:CreateDataSetImportTask'], 'Resource': '*'}]})
            reader = team.client('m2', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'reader'})['AccessToken'])
            assert reader.get_batch_job_execution(applicationId=app, executionId=job)['jobName'] == 'PAYJOB'
            refused('AccessDeniedException', lambda: submit(reader, app, 'payjob.jcl', HLQ='DEMO'), 403)
            refused('AccessDeniedException', lambda: reader.create_application(name='theirs', engineType='microfocus', definition=definition('v1')), 403)
            refused('ResourceNotFoundException', lambda: other.client('m2').get_batch_job_execution(applicationId=app, executionId=job), 404)

            refused('ConflictException', lambda: m2.delete_application(applicationId=app), 409)
            m2.stop_application(applicationId=app)
            refused('ConflictException', lambda: m2.delete_environment(environmentId=env), 409)
            m2.delete_application_from_environment(applicationId=app, environmentId=env)
            m2.delete_environment(environmentId=env)
            m2.delete_application(applicationId=app)
            refused('ResourceNotFoundException', lambda: m2.get_data_set_details(applicationId=app, dataSetName='DEMO.PAY'), 404)
        finally:
            for one in (team, other):
                if one.process is not None:
                    one.stop()
    print('AWS Mainframe Modernization: a deployed application, COBOL and utility batch jobs, data set import and export, '
          'cancel, restart, permissions, two teams and deletion passed.')


if __name__ == '__main__':
    main()
