"""Local appointment practice in a native Connect Health domain. Synthetic visitors only."""
from contextlib import closing, contextmanager
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import re
import tempfile

from botocore.config import Config
from playwright.sync_api import expect

from aws_catalog import Team, refused
from reflow import assert_reflow
from scalar_reference import Reference

DOMAINS = '/_simulator/v1/connect-health-appointments/us-east-1/domains'
START = {'fixture': 'TrainingDay'}
LOCAL = Config(inject_host_prefix=False)


@contextmanager
def started(team):
    try:
        team.start()
        with closing(team.client('connecthealth', config=LOCAL)) as sdk:
            yield sdk
    finally:
        if team.process is not None:
            team.stop()


def local(team, path=DOMAINS, body=None, status=200, token=None, principal=None):
    headers = {'X-Simulator-Token': team.token if token is None else token, 'Content-Type': 'application/json'}
    if principal:
        headers['X-Simulator-Principal'] = principal
    with closing(HTTPConnection('127.0.0.1', team.port, timeout=5)) as connection:
        method = 'GET' if body is None else 'POST'
        connection.request(method, path, json.dumps(body) if body is not None else None, headers)
        response = connection.getresponse()
        data = response.read()
        assert response.status == status, (method, path, status, response.status)
        if status == 204:
            assert not data
            return
        assert response.headers.get_content_type() == 'application/json'
        result = json.loads(data)
        if status < 400:
            return result
        key = 'error' if status == 401 else 'message'
        assert set(result) == {key} and result[key]
        assert b'Visitor1' not in data and b'Visitor2' not in data


def command(before, action, slot='none', visitor='Visitor1'):
    return {'visitor': visitor, 'action': action, 'slot': slot, 'revision': before['revision']}


def schedule(team, path, result, before=None, request=None, outcome=None):
    """Check both the response and the persisted state, including unchanged slots and history."""
    assert re.fullmatch(r'[A-Za-z0-9_-]{1,128}', result['revision'])
    slots, history = {}, []
    if before is not None:
        assert result['revision'] != before['revision']
        slots = {item['visitor']: item['slot'] for item in before['appointments']}
        visitor, action = request['visitor'], request['action']
        previous = slots.get(visitor, 'none')
        if action in ('Book', 'Reschedule'):
            slots[visitor] = request['slot']
        elif action == 'Cancel':
            del slots[visitor]
        record = {'visitor': visitor, 'action': action, 'previousSlot': previous,
                  'slot': slots.get(visitor, 'none'), 'outcome': outcome}
        history = [record] + before['interactions'][:19]
    appointments = [{'visitor': visitor, 'slot': slots[visitor]} for visitor in sorted(slots)]
    assert result == {'revision': result['revision'], 'appointments': appointments, 'interactions': history}
    assert local(team, path) == result
    return result


def layout(page, width):
    page.set_viewport_size({'width': width, 'height': 900})
    assert_reflow(page)
    if os.environ.get('AXE_SCRIPT'):
        violations = page.evaluate("""async () => (await axe.run(document,
            {runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(v=>v.id)""")
        assert not violations, (width, violations)
    if os.environ.get('SIMULATOR_REPORTS'):
        page.screenshot(path=Path(os.environ['SIMULATOR_REPORTS']) / f'connect-health-appointments-{width}.png',
                        full_page=True)


def browser(team, path):
    errors = []
    with Reference(team) as reference:
        def loopback(route):
            if route.request.url.startswith(team.endpoint + '/'):
                route.continue_()
            else:
                errors.append('browser request outside this team')
                route.abort()

        reference.context.route('**/*', loopback)
        page = reference.context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(team.endpoint + '/_simulator/console/#/connect-health-appointments')
        expect(page.get_by_role('heading', name='Appointment practice', exact=True)).to_be_visible()
        if os.environ.get('AXE_SCRIPT'):
            page.evaluate(Path(os.environ['AXE_SCRIPT']).read_text())

        def click(label, suffix, body, status):
            url = team.endpoint + path + suffix
            with page.expect_response(lambda r: r.request.method == 'POST' and r.url == url) as sent:
                page.get_by_role('button', name=label, exact=True).click()
            response = sent.value
            assert response.status == status and response.request.post_data_json == body
            return response.json()

        def interact(before, label, action, outcome, slot='none', visible=None):
            body = command(before, action, slot)
            result = click(label, '/interactions', body, 200)
            recent = page.get_by_role('region', name='Recent interactions', exact=True)
            expect(recent.get_by_role('listitem').first).to_contain_text(visible or outcome)
            return schedule(team, path, result, before, body, outcome)

        initial = schedule(team, path, click('Start practice', '', START, 201))
        booked = interact(initial, 'Book 09:00', 'Book', 'Booked', '09:00')
        found = interact(booked, 'Look up appointment', 'Lookup', 'Found')
        layout(page, 1440)
        layout(page, 390)
        moved = interact(found, 'Move to 10:00', 'Reschedule', 'Rescheduled', '10:00')
        staff = interact(moved, 'Request interpreter', 'RequestInterpreter', 'NeedsStaff', visible='Needs staff')
        cancelled = interact(staff, 'Cancel appointment', 'Cancel', 'Cancelled')
        empty = interact(cancelled, 'Look up appointment', 'Lookup', 'NotBooked', visible='Not booked')
        assert_reflow(page)

        page.set_viewport_size({'width': 1440, 'height': 900})
        href = page.get_by_role('link', name='Appointments API reference', exact=True).get_attribute('href')
        assert href == '/_simulator/docs/connect-health-appointments.html'
        page.goto(team.endpoint + href)
        page.get_by_text('ListDomains', exact=True).first.click()
        operation = 'Test Request (get /_simulator/v1/connect-health-appointments/{region}/domains)'
        page.get_by_role('button', name=operation, exact=True).click()
        with page.expect_response(lambda r: r.request.method == 'GET' and r.url == team.endpoint + DOMAINS) as sent:
            page.get_by_role('button', name=re.compile('^Send get request to ')).click()
        response = sent.value
        assert response.status == 200 and response.request.header_value('cookie')
        assert not response.request.header_value('x-simulator-token') and not response.request.header_value('authorization')
        assert response.json() == local(team)
        assert not errors, errors
        return empty


def run(team, peer):
    with started(team) as sdk, started(peer) as other:
        domain = sdk.create_domain(name='fixture-ward')['domainId']
        assert sdk.get_domain(domainId=domain)['status'] == 'ACTIVE'
        assert [d['domainId'] for d in sdk.list_domains()['domains']] == [domain]
        path = f'{DOMAINS}/{domain}/practice'
        record = path + '/interactions'
        summary = {'domainId': domain, 'name': 'fixture-ward', 'enabled': False}
        assert local(team) == {'domains': [summary]}
        local(team, path, status=404)
        local(team, path, dict(START, notes='unsupported'), 400)
        local(team, path, {'fixture': 'Unknown'}, 400)
        empty = browser(team, path)
        assert local(team) == {'domains': [dict(summary, enabled=True)]}
        local(team, path, START, 409)
        book = command(empty, 'Book', '09:00')
        participant = team.control('POST', '/_simulator/v1/access', {'Principal': 'trainee'})['AccessToken']
        with closing(team.client('connecthealth', token=participant, config=LOCAL)) as denied:
            refused('AccessDeniedException', denied.list_domains, 401)
        for identity in ({'token': participant}, {'principal': 'trainee'}):
            local(team, DOMAINS, status=403, **identity)
            local(team, path, status=403, **identity)
            local(team, record, book, 403, **identity)
            local(team, path + '/end', {'revision': empty['revision']}, 403, **identity)
        local(peer, path, status=401, token=team.token)
        local(peer, record, book, 401, token=team.token)
        assert local(peer)['domains'] == [] and other.list_domains()['domains'] == []
        local(peer, path, status=404)
        local(peer, record, book, 404)
        local(team, path.replace('us-east-1', 'us-west-2'), status=404)
        local(team, DOMAINS.replace('us-east-1', 'ap-northeast-1'), status=400)
        for invalid in (dict(book, notes='unsupported'), dict(book, visitor='Visitor3'), dict(book, slot='09:30'),
                        dict(book, action='Unknown'), dict(book, action='Lookup'), command(empty, 'Book'),
                        dict(book, revision=1), {'revision': empty['revision']}):
            local(team, record, invalid, 400)
        local(team, record, command(empty, 'Cancel'), 409)
        local(team, record, command(empty, 'Reschedule', '10:00'), 409)
        assert local(team, path) == empty

        first = schedule(team, path, local(team, record, book), empty, book, 'Booked')
        local(team, record, command(empty, 'Book', '10:00', 'Visitor2'), 409)
        local(team, record, command(first, 'Book', '09:00', 'Visitor2'), 409)
        local(team, record, command(first, 'Book', '10:00'), 409)
        local(team, record, command(first, 'Reschedule', '09:00'), 409)
        assert local(team, path) == first
        second = command(first, 'Book', '10:00', 'Visitor2')
        both = schedule(team, path, local(team, record, second), first, second, 'Booked')
        local(team, record, command(both, 'Reschedule', '10:00'), 409)
        assert local(team, path) == both

    with started(team) as sdk:
        assert local(team, path) == both
        current = both
        for _ in range(13):  # Cross the 20-interaction history limit.
            lookup = command(current, 'Lookup', visitor='Visitor2')
            current = schedule(team, path, local(team, record, lookup), current, lookup, 'Found')
        local(team, path + '/end', {'revision': both['revision']}, 409)
        assert local(team, path) == current
        local(team, path + '/end', {'revision': current['revision']}, 204)
        local(team, path, status=404)
        assert local(team) == {'domains': [summary]}
        fresh = schedule(team, path, local(team, path, START, 201))
        assert fresh['revision'] != current['revision']
        local(team, record, command(current, 'Book', '11:00'), 409)
        again = command(fresh, 'Book', '11:00')
        schedule(team, path, local(team, record, again), fresh, again, 'Booked')

        # A second domain can use the same visitor and slot independently.
        sibling = sdk.create_domain(name='second-ward')['domainId']
        separate = f'{DOMAINS}/{sibling}/practice'
        initial = schedule(team, separate, local(team, separate, START, 201))
        reserve = command(initial, 'Book', '11:00')
        saved = schedule(team, separate, local(team, separate + '/interactions', reserve), initial, reserve, 'Booked')
        assert sdk.delete_domain(domainId=domain)['status'] == 'DELETING'
        refused('ResourceNotFoundException', lambda: sdk.get_domain(domainId=domain), 404)
        local(team, path, status=404)
        local(team, path, START, 404)
        assert local(team, separate) == saved
        sdk.delete_domain(domainId=sibling)
        assert local(team)['domains'] == [] and sdk.list_domains()['domains'] == []


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        run(Team(first), Team(second))
    print('Connect Health appointment practice passed SDK domains, console, Scalar, conflicts, isolation, restart and cleanup.')
