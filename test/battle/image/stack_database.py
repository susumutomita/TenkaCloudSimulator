#!/usr/bin/python3 -I
"""The DB instance of a stack, inside the virtual machine of that stack.

builder-user-data.sh installs this file and tenkacloud-database.service in every
image. The service runs only when the metadata address has settings, which is the
case for a stack that declares an AWS::RDS::DBInstance:

  settings  before PostgreSQL: gets the settings, gives this machine the private
            address of the DB instance and writes the configuration
  ready     after PostgreSQL: makes the master user and the database, and reports
            the version that runs

The engine's own superuser is called rdsadmin, as on Amazon RDS. Its socket is not
the usual one, so a PostgreSQL that an exercise installs does not meet it.
"""
import json
import os
import pathlib
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.request

METADATA = 'http://169.254.169.254'
SETTINGS = pathlib.Path('/etc/tenkacloud/database.json')
DATA = pathlib.Path('/var/lib/pgsql/tenkacloud')
HOSTS = pathlib.Path('/etc/hosts')
SOCKET = '/run/tenkacloud-database'
RUN, SKIP, FAIL = 0, 1, 255  # what ExecCondition= makes of an exit status


def call(method, path, headers, body=None):
    request = urllib.request.Request(METADATA + path, method=method, headers=headers, data=body)
    direct = urllib.request.build_opener(urllib.request.ProxyHandler({}))  # never the recorded web answers
    with direct.open(request, timeout=5) as response:
        return response.read().decode()


def database(method, body=None):
    """The answer of the simulator, or None when it has no settings for this machine."""
    for attempt in range(60):
        try:
            token = call('PUT', '/latest/api/token', {'X-aws-ec2-metadata-token-ttl-seconds': '60'})
            return call(method, '/_simulator/database', {'X-aws-ec2-metadata-token': token}, body)
        except urllib.error.HTTPError as error:
            if error.code == 404:
                return None
            raise
        except OSError:  # the network of the machine is not up yet
            time.sleep(1)
    raise OSError('the metadata address does not answer')


def private(path, text, owner=None):
    """Writes a file that only its owner can read."""
    descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(descriptor, 'w') as file:
        file.write(text)
    if owner:
        shutil.chown(path, owner, owner)


def configuration(settings):
    return '\n'.join([
        f"listen_addresses = '{settings['Address'] if settings['Reachable'] else ''}'",
        f"port = {settings['Port']}",
        f"unix_socket_directories = '{SOCKET}'",
        'ssl = on', ''])


def hosts(text, settings):
    """/etc/hosts with the endpoint, which no name server knows."""
    lines = [line for line in text.splitlines() if settings['Endpoint'] not in line.split()]
    return '\n'.join([*lines, f"{settings['Address']} {settings['Endpoint']}", ''])


def prepare():
    if not SETTINGS.exists():
        answer = database('GET')
        if answer is None:
            return SKIP
        SETTINGS.parent.mkdir(exist_ok=True)
        private(SETTINGS, answer)
    settings = json.loads(SETTINGS.read_text())
    if settings['Reachable']:  # otherwise a connection leaves the machine and nothing answers it
        subprocess.run(['ip', 'address', 'replace', settings['Address'] + '/32', 'dev', 'lo'], check=True)
    HOSTS.write_text(hosts(HOSTS.read_text(), settings))
    if not (DATA / 'server.key').exists():
        private(DATA / 'server.key', '', 'postgres')
        subprocess.run(['openssl', 'req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:prime256v1', '-nodes', '-days', '3650', '-subj',
                        '/CN=TenkaCloud simulator database', '-addext', 'subjectAltName=DNS:' + settings['Endpoint'],
                        '-keyout', str(DATA / 'server.key'), '-out', str(DATA / 'server.crt')], check=True, stderr=subprocess.DEVNULL)
    private(DATA / 'tenkacloud.conf', configuration(settings), 'postgres')
    return RUN


def quoted(text, mark):
    return mark + text.replace(mark, mark * 2) + mark


def setup(settings):
    """The SQL for the master user and the database; a restart may run it again."""
    user, name = settings['Username'], settings['Database']
    role, owner = quoted(user, "'"), quoted(user, '"')
    lines = [
        # In PostgreSQL 15 a role with CREATEROLE can grant itself every role but a
        # superuser, so also these, which give the files and programs of the machine.
        "DELETE FROM pg_authid WHERE rolname IN ('pg_execute_server_program', 'pg_read_server_files', 'pg_write_server_files');",
        r"SELECT 'CREATE ROLE rds_superuser NOLOGIN' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'rds_superuser') \gexec",
        'GRANT pg_monitor, pg_signal_backend, pg_checkpoint TO rds_superuser WITH ADMIN OPTION;',
        rf"SELECT format('CREATE ROLE %I', {role}) WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = {role}) \gexec",
        f"ALTER ROLE {owner} LOGIN CREATEDB CREATEROLE PASSWORD {quoted(settings['Password'], chr(39))};",
        f'GRANT rds_superuser TO {owner};',
    ]
    for database_name in dict.fromkeys(filter(None, ['postgres', name])):
        text = quoted(database_name, "'")
        lines += [rf"SELECT format('CREATE DATABASE %I', {text}) WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = {text}) \gexec",
                  f"ALTER DATABASE {quoted(database_name, chr(34))} OWNER TO {owner};"]
    return '\n'.join([*lines, ''])


def psql(settings, sql):
    command = ['runuser', '-u', 'postgres', '--', 'psql', '-X', '-q', '-A', '-t', '-v', 'ON_ERROR_STOP=1', '-h', SOCKET, '-p', str(settings['Port']),
               '-U', 'rdsadmin', '-d', 'postgres']
    return subprocess.run(command, input=sql, check=True, stdout=subprocess.PIPE, text=True, cwd='/').stdout.strip()


def finish():
    settings = json.loads(SETTINGS.read_text())
    if 'Password' in settings:
        psql(settings, setup(settings))
        version = psql(settings, 'SHOW server_version;').split()[0]
        database('PUT', json.dumps({'Version': version}).encode())
        del settings['Password']
        private(SETTINGS, json.dumps(settings))
    return 0


if __name__ == '__main__':
    try:
        sys.exit({'settings': prepare, 'ready': finish}[sys.argv[1]]())
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        print(f'tenkacloud-database: {error}', file=sys.stderr)
        sys.exit(FAIL)
