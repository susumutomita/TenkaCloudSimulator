"""Rehearsal probe evidence against the Simulator's checked-in wire snapshots.

Execute the actual probe and score functions with deterministic wire replies. No
guest, Host process or network is involved: this tests the evidence consumer,
not whether any given participant or service is up.
"""
import ast
import copy
import json
import math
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
            'operator_json': self.command, 'urllib': urllib, 'json': json, 'math': math,
            'report': self.report, 'stamp': lambda: 'fixed', 'save': lambda: None, 'log': lambda _: None,
            'SCORING': {'pointsPerSuccess': 100, 'failurePenalty': -100,
                        'endpoints': [{'slot': s, 'expectStatus': [200], 'path': p}
                                      for s, (_, p) in SLOTS.items()]}}
        names = {'start_probe', 'probe_start_request', 'probe_refused_after_seal', 'probe_slot',
                 'probe_wire_millis', 'probe_route_matches', 'validate_probe_snapshot', 'score_round',
                 'ProbeEvidenceError', 'probe_control_failure', 'wait_for_guest_api'}
        tree = ast.parse(SOURCE.read_text(), filename=str(SOURCE))
        for node in tree.body:
            if (isinstance(node, ast.Assign) and len(node.targets) == 1
                    and isinstance(node.targets[0], ast.Name) and node.targets[0].id == 'PRE_ROUTE_WARMUP'):
                self.ns['PRE_ROUTE_WARMUP'] = ast.literal_eval(node.value)
        tree.body = [n for n in tree.body if isinstance(n, (ast.FunctionDef, ast.ClassDef)) and n.name in names]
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
            reply = self.api_snapshot(reply) if slot == 'api' else copy.deepcopy(SNAPSHOTS[reply])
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

    def api_snapshot(self, state, *, key=None, delta=0):
        snapshot = copy.deepcopy(SNAPSHOTS[state])
        if snapshot is not None:
            snapshot['service'] = self.receipt['slots']['api']['service']
            for key_name in ('startedAtMs', 'deadlineMs'):
                snapshot[key_name] += delta
            if key is not None:
                snapshot['key'] = key
            if 'route' in snapshot:
                snapshot['route']['peerPort'] = 8080
            obs = (snapshot.get('result') or {}).get('observation')
            if obs:
                obs['route']['peerPort'], obs['path'] = 8080, '/healthz'
                for key_name in ('startedAtMs', 'receivedAtMs'):
                    obs[key_name] += delta
        return snapshot

    def test_pre_terminal_retries_only_retained_no_route_failures_with_a_fresh_key(self):
        for state in ('probe_failed', 'deadline_exceeded'):
            with self.subTest(state=state):
                self.clock = 0
                self.requests.clear()
                second_key = 'b' * 32
                keys = iter((self.key, second_key))
                self.ns['secrets'] = SimpleNamespace(token_hex=lambda _: next(keys))
                no_route = self.api_snapshot(state)
                del no_route['route']
                before = copy.deepcopy(self.report)
                self.responses['api'] = [no_route, self.api_snapshot('success', key=second_key, delta=10000)]
                phase = {}
                observation = self.ns['wait_for_guest_api'](self.receipt, 25, phase)
                self.assertEqual(observation['httpStatus'], 200)
                self.assertEqual(self.requests, [('api', 'start', self.key), ('api', 'start', second_key)])
                self.assertEqual(self.clock, 10)
                self.assertEqual(self.report, before)
                self.assertEqual(phase['probeReadiness'], {'reason': 'guest-ready'})

    def test_pre_terminal_recoverable_failures_do_not_extend_the_overall_wait(self):
        no_route = self.api_snapshot('probe_failed')
        del no_route['route']
        self.responses['api'] = [no_route]
        seen_timeouts = []

        def capture_timeout(url, payload, *, timeout):
            seen_timeouts.append(timeout)
            return self.command(url, payload)

        self.ns['operator_json'] = capture_timeout
        phase = {}
        self.assertIsNone(self.ns['wait_for_guest_api'](self.receipt, 4, phase))
        self.assertEqual(self.clock, 4)
        self.assertEqual(seen_timeouts, [4])
        self.assertEqual(self.requests, [('api', 'start', self.key)])
        self.assertEqual(phase['probeReadiness'], {'reason': 'pre-route-probe-failed', 'command': 'start',
                                                   'end': 'budget-exhausted'})
        self.assertEqual(self.report, {'score': {'total': 0, 'rounds': []}})

    def test_pre_terminal_malformed_canceled_or_control_failure_is_not_retried(self):
        no_route_success = self.api_snapshot('success')
        del no_route_success['route']
        wrong_route = self.api_snapshot('success')
        wrong_route['route']['localIP'] = '192.0.2.99'
        wrong_clock = self.api_snapshot('probe_failed')
        del wrong_clock['route']
        wrong_clock['clockDomain'] = 'not-the-receipt-clock'
        wrong_binding = self.api_snapshot('probe_failed')
        del wrong_binding['route']
        wrong_binding['binding'] = {}
        canceled = self.api_snapshot('canceled')
        del canceled['route']
        invalid_window = self.api_snapshot('deadline_exceeded')
        del invalid_window['route']
        invalid_window['deadlineMs'] = invalid_window['startedAtMs'] + 8001
        null_route = self.api_snapshot('probe_failed')
        null_route['route'] = None  # real Go v1 omits this field before allocation
        cases = ((self.api_snapshot('expired-no-route'), 'settled-route-missing'),
                 (no_route_success, 'settled-route-missing'),
                 (invalid_window, 'snapshot-window-invalid'), (null_route, 'settled-route-missing'),
                 (wrong_route, 'snapshot-route-mismatch'), (wrong_clock, 'snapshot-clock-mismatch'),
                 (wrong_binding, 'snapshot-identity-or-flags-invalid'), (canceled, 'probe-canceled'),
                 ((409, b'Battle admission sealed\n'), 'control-sealed'),
                 ((409, b'Battle command outcome unavailable\n'), 'control-outcome-unavailable'),
                 ((403, b'private or arbitrary error body'), 'control-forbidden'),
                 ((200, b'not valid JSON'), 'control-json-invalid'))
        for reply, reason in cases:
            with self.subTest(reason=reason):
                self.requests.clear()
                self.responses['api'] = [reply, 'success']
                phase = {}
                with self.assertRaises(RuntimeError):
                    self.ns['wait_for_guest_api'](self.receipt, 30, phase)
                self.assertEqual(phase['probeReadiness'], {'reason': reason, 'command': 'start'})
                self.assertEqual(self.requests, [('api', 'start', self.key)])
                self.assertEqual(self.report, {'score': {'total': 0, 'rounds': []}})

    def test_pre_terminal_no_route_error_must_settle_first(self):
        no_route = self.api_snapshot('probe_failed')
        del no_route['route']
        no_route['settled'] = False
        self.responses['api'] = [no_route]
        phase = {}
        with self.assertRaises(TimeoutError):
            self.ns['wait_for_guest_api'](self.receipt, 15, phase)
        self.assertEqual(self.requests.count(('api', 'start', self.key)), 1)
        self.assertEqual(self.clock, 12)
        self.assertEqual(phase['probeReadiness'], {'reason': 'control-timeout'})
        self.assertEqual(self.report, {'score': {'total': 0, 'rounds': []}})

    def test_the_same_pre_route_failures_never_score_after_registration(self):
        for state in ('probe_failed', 'deadline_exceeded'):
            with self.subTest(state=state):
                no_route = self.api_snapshot(state)
                del no_route['route']
                self.assert_no_round(['success'], [no_route])

    def test_pre_terminal_classification_identifies_the_failed_read(self):
        self.responses['api'] = ['ready-unsettled', (409, b'Battle command outcome unavailable\n')]
        phase = {}
        with self.assertRaises(RuntimeError):
            self.ns['wait_for_guest_api'](self.receipt, 30, phase)
        self.assertEqual(self.requests, [('api', 'start', self.key), ('api', 'read', self.key)])
        self.assertEqual(phase['probeReadiness'], {'reason': 'control-outcome-unavailable', 'command': 'read'})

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
