"""Operator-supplied synthetic Savings Plans offerings for the end-to-end runs.

The simulator has no offerings of its own. These are fixture data, not AWS prices.
"""
from contextlib import contextmanager
import json
from pathlib import Path
import tempfile
import time

ALL_UPFRONT = '11111111-1111-4111-8111-111111111111'
PARTIAL_UPFRONT = '22222222-2222-4222-8222-222222222222'
NO_UPFRONT = '33333333-3333-4333-8333-333333333333'
RETURNABLE_COMMITMENT = '2'


def offerings():
    rate = {'rate': '0.05', 'unit': 'Hrs', 'productType': 'EC2', 'serviceCode': 'AmazonEC2',
            'usageType': 'BoxUsage:m5.large', 'operation': 'RunInstances',
            'properties': [{'name': 'region', 'value': 'us-east-1'}, {'name': 'instanceType', 'value': 'm5.large'}]}

    def offering(identifier, option, rates):
        return {'offeringId': identifier, 'productTypes': ['EC2', 'Fargate', 'Lambda'], 'planType': 'Compute',
                'description': 'Synthetic fixture plan', 'paymentOption': option, 'durationSeconds': 31536000,
                'currency': 'USD', 'serviceCode': 'ComputeSavingsPlans', 'usageType': 'ComputeSP:1yr',
                'operation': '', 'properties': [], 'rates': rates}
    return {'offerings': [offering(ALL_UPFRONT, 'All Upfront', [rate]), offering(PARTIAL_UPFRONT, 'Partial Upfront', []),
                          offering(NO_UPFRONT, 'No Upfront', [rate])]}


@contextmanager
def offerings_flags():
    with tempfile.TemporaryDirectory(prefix='tcsim-savingsplans-') as directory:
        path = Path(directory) / 'offerings.json'
        path.write_text(json.dumps(offerings()))
        yield ('--savingsplans-offerings-file', str(path))


def fixture_values():
    """A queued purchase starts one day from now, inside the three-year bound."""
    return {'queued_start': int(time.time()) + 86400}
