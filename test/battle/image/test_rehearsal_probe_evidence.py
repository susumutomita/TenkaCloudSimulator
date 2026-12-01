"""Rehearsal probe evidence against the Simulator's checked-in wire snapshots.

Execute the actual probe and score functions with deterministic wire replies. No
guest, Host process or network is involved: this tests the evidence consumer,
not whether any given participant or service is up.
"""
import ast
import copy
import json
from pathlib import Path
from types import SimpleNamespace
import unittest
import urllib.parse


TEST_DIR = Path(__file__).resolve().parents[2]
SOURCE = TEST_DIR / 'battle/rehearsal.py'
SNAPSHOTS = {item['name']: item['snapshot'] for item in json.loads(
    (TEST_DIR / 'fixtures/probe-operation-wire-v1.json').read_text())}
SLOTS = {'frontend': (80, '/'), 'api': (8080, '/healthz')}


class ProbeEvidence(unittest.TestCase):
    def setUp(self):
        self.requests = []
        self.responses = {'frontend': [], 'api': []}
        self.clock = 0
        self.report = {'score': {'total': 0, 'rounds': []}}
        self.key = SNAPSHOTS['success']['key']
        self.receipt = {'clockDomain': 'rehearsal', 'binding': {'endpoints': {}}, 'slots': {}}
        for slot, (port, path) in SLOTS.items():
            self.receipt['binding']['endpoints'][slot] = 'http://127.0.0.1/' + slot
            target = {key: SNAPSHOTS['success']['route'][key]
                      for key in ('localIP', 'peerIP', 'localMAC', 'peerMAC')}
            self.receipt['slots'][slot] = {
                'wireBinding': SNAPSHOTS['success']['binding'],
                'service': {'name': 'web' if slot == 'frontend' else 'api', 'port': port, 'path': path},
                'binding': {'target': {**target, 'peerPort': port, 'path': path}}}
        self.registered = {'frontend': 'http://guest', 'api': 'http://guest:8080'}
        self.ns = {
            'time': SimpleNamespace(time=lambda: 1700000000 + self.clock,
                                    monotonic=lambda: self.clock, sleep=self.sleep),
            'secrets': SimpleNamespace(token_hex=lambda _: self.key),
            'operator_json': self.command, 'urllib': urllib, 'json': json,
            'report': self.report, 'stamp': lambda: 'fixed', 'save': lambda: None, 'log': lambda _: None,
            'SCORING': {'pointsPerSuccess': 100, 'failurePenalty': -100,
                        'endpoints': [{'slot': s, 'expectStatus': [200], 'path': p}
                                      for s, (_, p) in SLOTS.items()]}}
        names = {'start_probe', 'probe_start_request', 'probe_refused_after_seal', 'probe_slot',
                 'probe_wire_millis', 'probe_route_matches', 'validate_probe_snapshot', 'score_round'}
        tree = ast.parse(SOURCE.read_text(), filename=str(SOURCE))
        tree.body = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in names]
        exec(compile(tree, str(SOURCE), 'exec'), self.ns)

    def sleep(self, seconds):
        self.clock += seconds

    def command(self, url, payload, **_):
        slot, action = url.rsplit('/', 2)[-2:]
        self.requests.append((slot, action, payload['key']))
        scripted = self.responses[slot]
        reply = scripted.pop(0) if len(scripted) > 1 else scripted[0]
        if isinstance(reply, tuple):
            return reply
        if isinstance(reply, str):
            reply = copy.deepcopy(SNAPSHOTS[reply])
            if slot == 'api' and reply is not None:
                reply['service'] = self.receipt['slots'][slot]['service']
                if 'route' in reply:
                    reply['route']['peerPort'] = 8080
                obs = (reply.get('result') or {}).get('observation')
                if obs:
                    obs['route']['peerPort'], obs['path'] = 8080, '/healthz'
        return 200, json.dumps(reply).encode()

    def score(self, frontend, api):
        self.responses = {'frontend': frontend, 'api': api}
        return self.ns['score_round']('healthy-1', self.registered, self.receipt)

    def assert_no_round(self, frontend, api):
        before = copy.deepcopy(self.report)
        with self.assertRaises((RuntimeError, TimeoutError)):
            self.score(frontend, api)
        self.assertEqual(self.report, before)

    def test_ready_but_unsettled_200_is_not_a_healthy_guest(self):
        self.assert_no_round(['ready-unsettled'], ['success'])
        self.assertEqual(self.requests[0][:2], ('frontend', 'start'))
        self.assertTrue(all(command == 'read' for _, command, _ in self.requests[1:]))

    def test_pending_or_unknown_never_becomes_a_penalty(self):
        for state in ('unknown', 'pending', 'allocated'):
            with self.subTest(state=state):
                self.assert_no_round(['success'], [state])

    def test_non_successful_control_reply_is_not_a_participant_failure(self):
        for failure in ([(403, b'denied')], [(409, b'Battle admission sealed\n')],
                        ['ready-unsettled', (409, b'outcome unavailable')]):
            with self.subTest(case=failure):
                self.assert_no_round(['success'], list(failure))

    def test_nonboolean_flags_and_malformed_final_result_do_not_commit(self):
        for attr, value in (('settled', 'false'), ('resultReady', 1), ('result', {}),
                            ('result', {'error': 'not-a-wire-result'}), ('version', True),
                            ('key', 'f' * 32), ('binding', {}), ('service', {})):
            with self.subTest(attr=attr, value=value):
                bad = copy.deepcopy(SNAPSHOTS['success'])
                bad[attr] = value
                self.assert_no_round([bad], ['success'])

    def test_real_terminal_outcomes_preserve_challenge_scoring(self):
        r = self.score(['pending', 'allocated', 'ready-unsettled', 'success'], ['success'])
        self.assertEqual(r['points'], 100)
        self.assertEqual(self.requests[:2], [('frontend', 'start', self.key), ('frontend', 'read', self.key)])
        for state in ('probe_failed', 'deadline_exceeded'):
            with self.subTest(state=state):
                self.assertEqual(self.score([state], ['success'])['points'], -100)
        unavailable = copy.deepcopy(SNAPSHOTS['success'])
        unavailable['result']['observation']['status'] = 503
        self.assertEqual(self.score([unavailable], ['success'])['points'], -100)
        self.assertEqual(self.report['score']['total'], -200)
        # Don't erase already committed rounds if the following one fails.
        self.assert_no_round(['success'], ['unknown'])

    def test_settled_expiry_before_start_is_not_a_participant_penalty(self):
        self.assert_no_round(['success'], ['expired-no-route'])
        self.assertEqual(self.requests[-1][:2], ('api', 'start'))

    def test_settled_preallocation_failure_is_not_a_participant_penalty(self):
        state = copy.deepcopy(SNAPSHOTS['probe_failed'])
        del state['route']
        self.assert_no_round([state], ['success'])

    def test_settled_cancellation_is_not_a_participant_penalty(self):
        self.assert_no_round(['success'], ['canceled'])

    def test_reads_cannot_replace_an_already_observed_route_or_result(self):
        changed = copy.deepcopy(SNAPSHOTS['success'])
        changed['route']['localPort'] += 1
        changed['result']['observation']['route']['localPort'] += 1
        self.assert_no_round(['allocated', changed], ['success'])

        failed = copy.deepcopy(SNAPSHOTS['probe_failed'])
        failed['settled'] = False
        self.assert_no_round([failed, 'success'], ['success'])
        self.assert_no_round(['allocated', 'unknown', 'success'], ['success'])

    def test_probe_cannot_pass_with_invalid_or_renewed_execution_window(self):
        concrete = SNAPSHOTS['success']
        for field, value in (('startedAtMs', True), ('startedAtMs', 0),
                             ('startedAtMs', (1 << 53) + 1),
                             ('deadlineMs', -1), ('deadlineMs', concrete['startedAtMs']),
                             ('deadlineMs', concrete['startedAtMs'] + 8001)):
            with self.subTest(field=field, value=value):
                changed = copy.deepcopy(concrete)
                changed[field] = value
                self.assert_no_round([changed], ['success'])
        # Preserve the 8 s shape, but exceed the issued original deadline.
        changed = copy.deepcopy(concrete)
        changed['startedAtMs'] += 1
        changed['deadlineMs'] = changed['startedAtMs'] + 8000
        self.assert_no_round([changed], ['success'])
        # A read does not refresh the existing operation's budget.
        changed['deadlineMs'] = concrete['deadlineMs'] + 1
        self.assert_no_round(['pending', changed], ['success'])

    def test_route_copies_cannot_substitute_for_the_receipt_target(self):
        for field, value in (('peerIP', '192.0.2.3'), ('localIP', '192.0.2.4'),
                             ('peerMAC', '02:00:00:00:00:03'), ('localMAC', '02:00:00:00:00:04'),
                             ('anyPeerPort', True), ('anyPeerPort', 0),
                             ('localPort', 39999), ('localPort', 41024)):
            with self.subTest(field=field, value=value):
                wrong = copy.deepcopy(SNAPSHOTS['success'])
                wrong['route'][field] = value
                wrong['result']['observation']['route'][field] = value
                self.assert_no_round([wrong], ['success'])

    def test_observation_cannot_precede_start_or_reach_deadline(self):
        concrete = SNAPSHOTS['success']
        for field, value in (('startedAtMs', concrete['startedAtMs'] - 1),
                             ('receivedAtMs', concrete['deadlineMs']),
                             ('receivedAtMs', concrete['deadlineMs'] + 1)):
            with self.subTest(field=field, value=value):
                wrong = copy.deepcopy(concrete)
                wrong['result']['observation'][field] = value
                self.assert_no_round([wrong], ['success'])

    def test_start_and_read_use_the_same_bounded_control_wait(self):
        timeouts = []

        def delayed_start(url, payload, *, timeout=None):
            timeouts.append(timeout)
            if payload['command'] == 'start':
                self.clock += 13
            return self.command(url, payload)

        self.ns['operator_json'] = delayed_start
        self.assert_no_round(['success'], ['success'])
        self.assertEqual(timeouts, [12.0])
        self.assertEqual(self.requests[-1][:2], ('frontend', 'start'))

    def test_wrong_or_malformed_observation_does_not_prove_availability(self):
        for attr, value in (('route', {}), ('path', '/wrong'), ('status', 700), ('status', True),
                            ('receivedAtMs', 0), ('startedAtMs', 'bad')):
            with self.subTest(attr=attr):
                bad = copy.deepcopy(SNAPSHOTS['success'])
                bad['result']['observation'][attr] = value
                self.assert_no_round([bad], ['success'])

    def test_control_read_returning_after_wait_does_not_prove_a_round(self):
        timeouts = []

        def delayed_read(url, payload, *, timeout=None):
            timeouts.append((payload['command'], timeout))
            if payload['command'] == 'read':
                self.clock += 13
            return self.command(url, payload)

        self.ns['operator_json'] = delayed_read
        self.assert_no_round(['ready-unsettled', 'success'], ['success'])
        self.assertEqual(timeouts, [('start', 12.0), ('read', 11.75)])

    def test_only_exact_start_refusal_proves_admission_is_sealed(self):
        for reply, expected in (
                ((409, b'Battle admission sealed\n'), True), ((403, b'denied'), False),
                ((409, b'Unknown Battle receipt\n'), False), ((409, b'Battle command outcome unavailable\n'), False),
                ('probe_failed', False), ('ready-unsettled', False)):
            with self.subTest(reply=reply):
                self.responses['frontend'] = [reply]
                self.assertEqual(self.ns['probe_refused_after_seal'](self.receipt, 'frontend'), expected)
        self.assertTrue(all(action == 'start' for _, action, _ in self.requests))


if __name__ == '__main__':
    unittest.main()
