"""Operator-supplied synthetic Trusted Advisor data for the end-to-end runs.

These are fixture data, not AWS findings. The checks the simulator evaluates
over its own resources follow them in every list.
"""
from contextlib import contextmanager
import json
from pathlib import Path
import tempfile

ACCOUNT = '000000000000'
STANDARD = f'arn:aws:trustedadvisor::{ACCOUNT}:recommendation/fixture-standard'
PRIORITY = f'arn:aws:trustedadvisor::{ACCOUNT}:recommendation/fixture-priority'
RESOURCE = f'arn:aws:trustedadvisor::{ACCOUNT}:recommendation-resource/fixture-standard/'


def data():
    def resource(identifier, status, region='us-east-1'):
        return {'id': identifier, 'awsResourceId': 'fixture-' + identifier, 'regionCode': region, 'status': status,
                'metadata': {'0': region}, 'lastUpdatedAt': '2026-11-01T00:00:00Z'}
    return {
        'checks': [{'id': 'fixture-check', 'name': 'Synthetic fixture check', 'description': 'Synthetic fixture data',
                    'awsServices': ['s3'], 'pillars': ['security'], 'source': 'manual', 'metadata': {'0': 'Region'}}],
        'recommendations': [
            {'id': 'fixture-standard', 'checkId': 'fixture-check', 'name': 'Synthetic standard recommendation',
             'description': 'Synthetic fixture data', 'type': 'standard', 'pillars': ['security'], 'awsServices': ['s3'],
             'source': 'manual', 'lastUpdatedAt': '2026-11-01T00:00:00Z',
             'resources': [resource('ok-1', 'ok'), resource('warn-1', 'warning', 'us-west-2'), resource('err-1', 'error')]},
            {'id': 'fixture-priority', 'name': 'Synthetic priority recommendation', 'description': 'Synthetic fixture data',
             'type': 'priority', 'pillars': ['fault_tolerance'], 'awsServices': ['rds'], 'source': 'manual',
             'lastUpdatedAt': '2026-11-02T00:00:00Z', 'createdBy': 'Synthetic account team', 'lifecycleStage': 'pending_response',
             'resources': [resource('db-1', 'warning')]},
        ]}


@contextmanager
def data_flags():
    with tempfile.TemporaryDirectory(prefix='tcsim-trustedadvisor-') as directory:
        path = Path(directory) / 'trustedadvisor.json'
        path.write_text(json.dumps(data()))
        yield ('--trustedadvisor-data-file', str(path))
