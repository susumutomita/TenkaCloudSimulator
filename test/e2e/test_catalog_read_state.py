"""Regression tests for the state comparison shared by the catalog browser checks."""
from contextlib import closing
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest

from catalog_read_state import read_state


class ReadStateTest(unittest.TestCase):
    source = 'servicequotas.amazonaws.com'
    operations = ('ListServices', 'GetServiceQuota')

    def setUp(self):
        root = tempfile.TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.path = Path(root.name) / 'catalog.db'
        with closing(sqlite3.connect(self.path)) as db:
            db.executescript("""
                CREATE TABLE aws_cloudtrail_events(seq INTEGER PRIMARY KEY AUTOINCREMENT,
                    region, source, name, read_only, username, record);
                CREATE TABLE resources(id INTEGER PRIMARY KEY AUTOINCREMENT, value);
                INSERT INTO resources(value) VALUES ('original');
            """)
            for name in ('PreviousRead', *reversed(self.operations)):
                event = {'readOnly': True, 'eventName': name, 'eventSource': self.source,
                         'awsRegion': 'us-east-1', 'userIdentity': {'principalId': 'simulator-admin'}}
                db.execute('INSERT INTO aws_cloudtrail_events VALUES (NULL,?,?,?,?,?,?)',
                           ('us-east-1', self.source, name, 'true', 'simulator-admin', json.dumps(event)))
                db.commit()
                if name == 'PreviousRead':
                    self.before = read_state(self.path, source_name=self.source)

    def check_reads(self, expected):
        read_state(self.path, source_name=self.source, since=self.before, operations=expected)

    def test_order_and_membership(self):
        self.check_reads(frozenset(self.operations))
        self.check_reads(self.operations[::-1])
        with self.assertRaises(AssertionError):
            self.check_reads(self.operations)
        with self.assertRaises(AssertionError):
            self.check_reads(frozenset(('GetServiceQuota', 'ListServiceQuotas')))

    def test_reject_changes_outside_expected_reads(self):
        original = self.path.read_bytes()
        for change in (
            "UPDATE resources SET value='changed'",
            "UPDATE sqlite_sequence SET seq=2 WHERE name='resources'",
            "CREATE INDEX changed ON resources(value)",
            "DELETE FROM aws_cloudtrail_events WHERE seq=1",
            "DELETE FROM aws_cloudtrail_events WHERE seq=2",
            "UPDATE aws_cloudtrail_events SET source='other' WHERE seq=3",
            "UPDATE aws_cloudtrail_events SET username='other' WHERE seq=2",
            "UPDATE aws_cloudtrail_events SET read_only='false' WHERE seq=2",
            "UPDATE aws_cloudtrail_events SET name='Other' WHERE seq=2",
            "UPDATE aws_cloudtrail_events SET region='other' WHERE seq=3",
            "UPDATE aws_cloudtrail_events SET record=replace(record,'simulator-admin','other') WHERE seq=3",
        ):
            with self.subTest(change=change):
                self.path.write_bytes(original)
                with closing(sqlite3.connect(self.path)) as db, db:
                    db.execute(change)
                with self.assertRaises(AssertionError):
                    self.check_reads(frozenset(self.operations))


if __name__ == '__main__':
    unittest.main()
