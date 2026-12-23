"""Operator-supplied synthetic AWS Control Catalog controls for the end-to-end runs.

The simulator has no controls of its own. These are fixture data, not AWS control definitions.
"""
from contextlib import contextmanager
import json
from pathlib import Path
import tempfile

GLOBAL_CONTROL = 'arn:aws:controlcatalog:::control/fixtureglobal1'
REGIONAL_CONTROL = 'arn:aws:controlcatalog:::control/fixtureregional1'
DOMAIN = {'Arn': 'arn:aws:controlcatalog:::domain/fixture1', 'Name': 'Synthetic domain'}
OBJECTIVE = {'Arn': 'arn:aws:controlcatalog:::objective/fixture1', 'Name': 'Synthetic objective'}
COMMON_CONTROL = {'Arn': 'arn:aws:controlcatalog:::common-control/fixture1', 'Name': 'Synthetic common control'}
SUMMARY = {'Description': 'Synthetic fixture data', 'CreateTime': '2024-05-01T00:00:00Z', 'LastUpdateTime': '2024-05-01T00:00:00Z'}


def controls():
    return {'domains': [DOMAIN | SUMMARY], 'objectives': [OBJECTIVE | SUMMARY | {'Domain': DOMAIN}],
            'commonControls': [COMMON_CONTROL | SUMMARY | {'Domain': DOMAIN, 'Objective': OBJECTIVE}], 'controls': [
        {'Arn': GLOBAL_CONTROL, 'Name': 'Synthetic fixture control', 'Description': 'Synthetic fixture data',
         'Behavior': 'PREVENTIVE', 'Severity': 'HIGH', 'RegionConfiguration': {'Scope': 'GLOBAL'},
         'Implementation': {'Type': 'AWS::Organizations::Policy', 'Identifier': 'FIXTURE_GLOBAL'},
         'Parameters': [{'Name': 'AllowedRegions'}], 'CreateTime': '2024-05-01T00:00:00Z'},
        {'Arn': REGIONAL_CONTROL, 'Name': 'Synthetic regional fixture control', 'Description': 'Synthetic fixture data',
         'Behavior': 'DETECTIVE', 'RegionConfiguration': {'Scope': 'REGIONAL', 'DeployableRegions': ['us-east-1']},
         'Implementation': {'Type': 'AWS::Config::ConfigRule', 'Identifier': 'FIXTURE_RULE'}},
    ]}


@contextmanager
def controls_flags():
    with tempfile.TemporaryDirectory(prefix='tcsim-controlcatalog-') as directory:
        path = Path(directory) / 'controls.json'
        path.write_text(json.dumps(controls()))
        yield ('--controlcatalog-controls-file', str(path))
