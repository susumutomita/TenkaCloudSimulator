"""Operator-supplied synthetic Amazon DevOps Guru insights for the end-to-end runs.

The simulator performs no DevOps Guru analysis. These are fixture data, not
the output of an AWS analysis.
"""
from contextlib import contextmanager
import json
from pathlib import Path
import tempfile

ONGOING = 'reactive-ongoing'
CLOSED = 'reactive-closed'
PROACTIVE = 'proactive-capacity'
TOKYO = 'reactive-tokyo'


def insights():
    return {'Insights': [
        {'Region': 'us-east-1', 'Type': 'REACTIVE', 'Id': ONGOING, 'Name': 'Errors in orders', 'Severity': 'HIGH',
         'Description': 'Synthetic fixture insight.', 'InsightTimeRange': {'StartTime': '2026-01-01T00:00:00Z'},
         'ResourceCollection': {'CloudFormation': {'StackNames': ['orders']}},
         'ServiceCollection': {'ServiceNames': ['LAMBDA']},
         'Recommendations': [{'Name': 'Raise concurrency', 'Description': 'Synthetic recommendation.'}],
         'Events': [{'Id': 'event-1', 'Time': '2026-01-01T00:05:00Z', 'EventSource': 'lambda.amazonaws.com',
                     'Name': 'UpdateFunctionCode', 'DataSource': 'AWS_CLOUD_TRAIL', 'EventClass': 'DEPLOYMENT'}]},
        {'Region': 'us-east-1', 'Type': 'REACTIVE', 'Id': CLOSED, 'Name': 'Latency in checkout', 'Severity': 'LOW',
         'InsightTimeRange': {'StartTime': '2025-06-01T00:00:00Z', 'EndTime': '2025-06-02T00:00:00Z'}},
        {'Region': 'us-east-1', 'Type': 'PROACTIVE', 'Id': PROACTIVE, 'Name': 'Table capacity', 'Severity': 'MEDIUM',
         'InsightTimeRange': {'StartTime': '2026-02-01T00:00:00Z'},
         'PredictionTimeRange': {'StartTime': '2026-02-10T00:00:00Z'}},
        {'Region': 'ap-northeast-1', 'Type': 'REACTIVE', 'Id': TOKYO, 'Name': 'Tokyo errors', 'Severity': 'HIGH',
         'InsightTimeRange': {'StartTime': '2026-03-01T00:00:00Z'}},
    ]}


@contextmanager
def insights_flags():
    with tempfile.TemporaryDirectory(prefix='tcsim-devopsguru-') as directory:
        path = Path(directory) / 'insights.json'
        path.write_text(json.dumps(insights()))
        yield ('--devopsguru-insights-file', str(path))
