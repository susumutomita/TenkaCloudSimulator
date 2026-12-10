"""Operator-supplied synthetic Compute Optimizer recommendations for the end-to-end runs.

The simulator analyzes nothing. These are fixture data, not AWS findings.
"""
from contextlib import contextmanager
import json
from pathlib import Path
import tempfile

ACCOUNT = '000000000000'
WEB = f'arn:aws:ec2:us-east-1:{ACCOUNT}:instance/i-0123456789abcdef0'
BATCH = f'arn:aws:ec2:us-east-1:{ACCOUNT}:instance/i-0123456789abcdef1'
TOKYO = f'arn:aws:ec2:ap-northeast-1:{ACCOUNT}:instance/i-0fedcba9'


def recommendations():
    def instance(arn, name, finding, reasons, cpu, option):
        return {'instanceArn': arn, 'instanceName': name, 'currentInstanceType': 'm5.xlarge', 'instanceState': 'running',
                'finding': finding, 'findingReasonCodes': reasons, 'lookBackPeriodInDays': 14,
                'utilizationSamples': [{'name': 'Cpu', 'values': cpu}],
                'recommendationOptions': [{'instanceType': option, 'rank': 1, 'performanceRisk': 1.0,
                                           'migrationEffort': 'VeryLow', 'platformDifferences': [],
                                           'projectedUtilizationSamples': [{'name': 'Cpu', 'values': [v * 2 for v in cpu]}]}]}
    return {'provenance': {'source': 'TenkaCloudSimulator end-to-end fixture', 'generatedBy': 'test/e2e/compute_optimizer.py'},
            'instanceRecommendations': [
                instance(WEB, 'fixture-web', 'Overprovisioned', ['CPUOverprovisioned'], [12.5, 40.125, 33], 'm5.large'),
                instance(BATCH, 'fixture-batch', 'Underprovisioned', ['CPUUnderprovisioned'], [49, 48.5], 'm5.2xlarge'),
                instance(TOKYO, 'fixture-tokyo', 'Overprovisioned', ['CPUOverprovisioned'], [5, 7.25], 'm5.large')]}


@contextmanager
def recommendations_flags():
    with tempfile.TemporaryDirectory(prefix='tcsim-compute-optimizer-') as directory:
        path = Path(directory) / 'recommendations.json'
        path.write_text(json.dumps(recommendations()))
        yield ('--compute-optimizer-recommendations-file', str(path))
