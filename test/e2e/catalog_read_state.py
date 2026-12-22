"""Compare the complete stored state and verify every new CloudTrail read."""
from contextlib import closing
import hashlib
import json
import sqlite3


def read_state(path, *, source_name, expected_region='us-east-1', since=None, operations=(), principal='simulator-admin', denied=False):
    """Require an unchanged database except for the exact CloudTrail append."""
    with closing(sqlite3.connect(path.resolve().as_uri() + '?mode=ro', uri=True)) as db:
        db.execute('BEGIN')
        audit = 'aws_cloudtrail_events'
        high, = db.execute('SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name=?),0)', (audit,)).fetchone()
        assert db.execute('SELECT COALESCE(max(seq),0) FROM aws_cloudtrail_events').fetchone() == (high,)
        start = high if since is None else since[1]
        assert high == start + len(operations), 'Unexpected CloudTrail sequence change'
        # Retain all old audit records, all other sequence values and every application table.
        content = {'schema': list(db.execute('SELECT type,name,tbl_name,sql FROM sqlite_master ORDER BY type,name'))}
        for name, in db.execute("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name"):
            query = 'SELECT * FROM "' + name.replace('"', '""') + '"'
            if name == audit:
                rows = db.execute(query + ' WHERE seq <= ?', (start,))
            elif name == 'sqlite_sequence':
                rows = db.execute(query + ' WHERE name <> ?', (audit,))
            else:
                rows = db.execute(query)
            content[name] = sorted(map(repr, rows))
        digest = hashlib.sha256(json.dumps(content, sort_keys=True).encode()).digest()
        if since is None:
            return digest, high
        assert digest == since[0], 'A read modified stored state or previous audit history'
        events = db.execute('SELECT seq,region,source,name,read_only,username,record '
                            'FROM aws_cloudtrail_events WHERE seq > ? ORDER BY seq', (start,))
        observed = []
        for index, row in enumerate(events, 1):
            seq, region, source, name, flag, user, record = row
            assert seq == start + index and flag == 'true'
            observed.append(name)
            assert region == expected_region and source == source_name
            assert user == principal
            event = json.loads(record)
            assert event['readOnly'] is True and event['eventName'] == name
            assert event['eventSource'] == source and event['awsRegion'] == region
            assert event['userIdentity']['principalId'] == principal
            assert event.get('errorCode') == ('ForbiddenException' if denied else None)
        if isinstance(operations, frozenset):
            assert sorted(observed) == sorted(operations)
        else:
            assert tuple(observed) == tuple(operations)
