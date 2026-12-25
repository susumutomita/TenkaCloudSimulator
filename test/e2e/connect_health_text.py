"""Send synthetic clinical text to the refused operations of Amazon Connect Health.

Each must answer 501, and the text must be neither in the files nor in the
error output of the simulator. The boto3 of scripts/requirements-test.txt has no
Connect Health client. The service-scripts job of a manual CI run starts this
with the newer SDK of test/e2e/requirements-newer-models.txt.
"""
from pathlib import Path
import signal
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team, call

TEXT = 'synthetic-note-5b1e07'
OUTPUT = {'s3OutputPath': 's3://fixture-output/'}


def refused(function, **arguments):
    try:
        function(**arguments)
    except ClientError as error:
        answer = error.response
        assert (answer['Error']['Code'], answer['ResponseMetadata']['HTTPStatusCode']) == ('UnknownOperationException', 501), answer
        assert TEXT not in str(answer), answer
        return
    raise AssertionError('a clinical operation answered')


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-health-') as directory:
        team = Team(directory)
        team.start()
        try:
            # The official host prefixes of these operations cannot address loopback.
            health = team.client('connecthealth', config=Config(inject_host_prefix=False))
            domain = call(health, 'create_domain', name='ward')['domainId']
            refused(health.start_medical_coding_job, domainId=domain, text=TEXT, outputDataConfig=OUTPUT)
            refused(health.start_patient_insights_job, domainId=domain, patientContext={'patientId': TEXT}, insightsContext={'insightsType': 'PRE_VISIT'},
                    encounterContext={'encounterReason': TEXT}, userContext={'role': 'CLINICIAN', 'userId': TEXT},
                    inputDataConfig={'fhirServer': {'fhirEndpoint': 'https://fhir.invalid/' + TEXT, 'oauthToken': TEXT}}, outputDataConfig=OUTPUT)
            refused(health.submit_feedback, domainId=domain, artifactSourceId='00000000-0000-4000-8000-000000000000', artifactType='CLINICAL_DOC',
                    signedArtifactS3Uri='s3://fixture-output/' + TEXT, comments=TEXT)
            assert [d['name'] for d in call(health, 'list_domains')['domains']] == ['ward']
        finally:
            process = team.process
            process.send_signal(signal.SIGTERM)
            output = process.communicate(timeout=10)[1]
        kept = {path.name: path.read_bytes() for path in Path(directory).rglob('*') if path.is_file()}
        assert b'ward' in b''.join(kept.values()), 'the domain itself was not stored'
        for name, content in {**kept, 'error output': output}.items():
            assert TEXT.encode() not in content, name + ' holds clinical text'
    print('Connect Health keeps no clinical text')


if __name__ == '__main__':
    main()
