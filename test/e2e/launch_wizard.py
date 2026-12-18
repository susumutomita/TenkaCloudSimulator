"""Operator-supplied local Launch Wizard workload definitions for the end-to-end runs.

The simulator has no workloads of its own. These are fixture definitions, not AWS content.
"""
from contextlib import contextmanager
import json
from pathlib import Path
import tempfile

WORKLOAD = 'LocalApp'
PATTERN = 'Single'
VALID_SPECIFICATIONS = {'KeyPairName': 'local-key', 'EnableEbsVolumeEncryption': 'No'}


def workloads():
    return {'workloads': [{
        'workloadName': WORKLOAD, 'displayName': 'Local application', 'status': 'ACTIVE',
        'deploymentPatterns': [
            {'deploymentPatternName': PATTERN, 'displayName': 'Single instance', 'status': 'ACTIVE', 'workloadVersionName': 'v2026-01',
             'specifications': [
                 {'name': 'KeyPairName', 'required': 'Yes', 'description': 'EC2 key pair name.'},
                 {'name': 'EnableEbsVolumeEncryption', 'required': 'Yes', 'allowedValues': ['Yes', 'No']},
                 {'name': 'EbsKmsKeyArn', 'required': 'Yes',
                  'conditionals': [{'name': 'EnableEbsVolumeEncryption', 'comparator': 'Equal', 'value': 'Yes'}]}]},
            {'deploymentPatternName': 'Retired', 'status': 'INACTIVE', 'specifications': [{'name': 'KeyPairName', 'required': 'No'}]}]}]}


@contextmanager
def workloads_flags():
    with tempfile.TemporaryDirectory(prefix='tcsim-launchwizard-') as directory:
        path = Path(directory) / 'workloads.json'
        path.write_text(json.dumps(workloads()))
        yield ('--launchwizard-workloads-file', str(path))
