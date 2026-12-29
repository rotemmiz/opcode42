#!/usr/bin/env python3
"""Pair direct session-shell wire/history contracts; disclose duplicate-side-effect prevention."""
import argparse
import base64
import difflib
from hashlib import sha256
import http.client
import json
from pathlib import Path
import re
import socket
import sys
import tempfile
import threading
import time

sys.dont_write_bytecode = True
from capture import normalize, probe
from capture_event_filters import read_event
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import HOST, PASSWORD, USER, credential, prepare, server
from v2_daemon import select_daemon

SESSION = 'ses_direct_shell_fixture'
PATH = '/api/session/' + SESSION
SHELL_EVENTS = ('shell.created', 'session.shell.started', 'shell.exited', 'session.shell.ended', 'session.inbox.enqueued')
HISTORY_PAGE = 1 << 20
OVERSIZE_HEAD = 'oversize head\n'
OVERSIZE_BODY_SIZE = 1_200_000
OVERSIZE_TAIL = '\noversize tail marker\n'
OVERSIZE_COMMAND = (
    "printf 'oversize head\\n'; "
    f"head -c {OVERSIZE_BODY_SIZE} /dev/zero | tr '\\000' q; "
    "printf '\\noversize tail marker\\n'"
)


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def collect(daemon, state, records, duplicate):
    env = isolated_environment(state)
    env['SHELL'] = '/bin/sh'
    env['OPENCODE_CONFIG_CONTENT'] = json.dumps({'shell': '/bin/sh'})
    workspace, _, _, _, _, _, project = prepare(state, env)
    if daemon.source == 'pinned-release':
        spool = state / 'data' / 'opencode' / 'shell' / project
    else:
        workspace_hash = sha256(str(workspace).encode()).hexdigest()
        spool = state / 'data' / 'opcode42' / 'shell' / workspace_hash
    # Normalize the private implementation-specific spool directory. The
    # filename remains tied to the same shell identity everywhere in the trace.
    mappings = {str(spool): '<private-shell-output>', str(workspace): '<workspace>',
                str(state): '<fixture>', project: '<project>'}
    frames, errors = [], []
    pending_ids = []
    stop = threading.Event()

    def stable(value, key=''):
        if isinstance(value, dict):
            return {k: stable(v, k) for k, v in value.items()}
        if isinstance(value, list):
            return [stable(v, key) for v in value]
        if key in ('started', 'completed') and type(value) is int:
            return '<timestamp>'
        if key == 'ref' and isinstance(value, str) and re.fullmatch(r'err_[a-zA-Z0-9]+', value):
            return '<error-ref>'
        if key in ('previous', 'next') and isinstance(value, str):
            try:
                decoded = json.loads(base64.urlsafe_b64decode(value + '=' * (-len(value) % 4)))
                return {'decoded': stable(decoded)}
            except (ValueError, UnicodeDecodeError):
                pass
        value = normalize(value, mappings, key)
        if key in ('output', 'text') and isinstance(value, str) and len(value) > 32 << 10:
            content = value.encode()
            return {'bytes': len(content), 'sha256': sha256(content).hexdigest()}
        return value

    def record(label, value):
        records[label] = stable(value)

    with server(daemon, state, workspace, env) as (port, pid, discovery):
        require(discovery.get('body', {}).get('pid') == pid, 'readiness did not identify launched daemon')
        def call(label, method, path, body=None, authorization=True):
            connection = http.client.HTTPConnection(HOST, port, timeout=10)
            headers = {'Accept': 'application/json'}
            if authorization:
                headers['Authorization'] = 'Basic ' + credential()
            if body is not None:
                headers['Content-Type'] = 'application/json'
            try:
                connection.request(method, path, json.dumps(body).encode() if body is not None else None, headers)
                response = connection.getresponse()
                raw = response.read()
                media = response.getheader('Content-Type')
                result = {'status': response.status, 'media_type': media.split(';')[0] if media else None}
                if raw:
                    result['body'] = json.loads(raw) if result['media_type'] == 'application/json' else raw.decode()
                if label:
                    record(label, result)
                return result
            finally:
                connection.close()

        connection = http.client.HTTPConnection(HOST, port, timeout=15)
        connection.request('GET', '/api/event', headers={'Authorization': 'Basic ' + credential(), 'Accept': 'text/event-stream'})
        stream = connection.getresponse()
        require(stream.status == 200 and read_event(stream)['type'] == 'server.connected', 'SSE connection failed')
        def reader():
            try:
                while True:
                    event = read_event(stream, max_bytes=2 << 20)
                    if event['type'] in (*SHELL_EVENTS, 'session.execution.started', 'session.inbox.delivered'):
                        frames.append(event)
            except Exception as error:
                if not stop.is_set():
                    errors.append(str(error))
        threading.Thread(target=reader, daemon=True).start()
        try:
            call('create', 'POST', '/api/session', {'id': SESSION, 'title': 'Direct shell fixture'})
            for label, path, body in (
                ('missing-command', PATH, {}), ('null-command', PATH, {'command': None}),
                ('numeric-command', PATH, {'command': 2}), ('invalid-id', PATH, {'command': 'true', 'id': 'bad'}),
                ('null-id', PATH, {'command': 'true', 'id': None}),
                ('invalid-session', '/api/session/bad', {'command': 'true'}),
                ('missing-session', '/api/session/ses_missing', {'command': 'true'}),
            ):
                # null id is valid and executes, so exercise it with normal event assertions below.
                if label == 'null-id':
                    continue
                call(label, 'POST', path + '/shell', body)
            call('unauthenticated', 'POST', PATH + '/shell', {'command': 'true'}, authorization=False)

            def settle_events(label, start, message_id=None):
                deadline = time.monotonic() + 5
                while not any(e['type'] == 'session.inbox.enqueued' for e in frames[start:]):
                    require(time.monotonic() < deadline, f'{label}: shell result SSE missing; reader errors {errors}')
                    time.sleep(.01)
                batch = frames[start:]
                observed = tuple(e['type'] for e in batch)
                require(observed == SHELL_EVENTS, f'{label}: wrong event order {observed}')
                info = batch[0]['data']['info']
                identifier = info['id']
                require(re.fullmatch(r'sh_[a-zA-Z0-9]+', identifier), f'{label}: invalid shell identity {identifier!r}')
                require(Path(info['file']) == spool / (identifier + '.out'), f'{label}: unexpected private output path')
                require(batch[1]['data']['shell']['id'] == identifier and batch[2]['data']['id'] == identifier
                        and batch[3]['data']['shell']['id'] == identifier, f'{label}: shell ID changed during execution')
                require(batch[1]['data']['shell']['file'] == info['file']
                        and batch[3]['data']['shell']['file'] == info['file'], f'{label}: shell file changed during execution')
                mappings[identifier] = '<shell-' + label + '>'
                started = batch[1]
                if message_id:
                    require(started['id'] == message_id.replace('msg_', 'evt_', 1), f'{label}: supplied ID not reflected in started event')
                else:
                    message_id = started['id'].replace('evt_', 'msg_', 1)
                    mappings[message_id] = '<message-' + label + '>'
                for event in batch:
                    mappings[event['id']] = '<event-' + label + '-' + event['type'] + '>'
                    if event['type'].startswith('session.'):
                        require(event['durable']['version'] == 1 and event['durable']['aggregateID'] == SESSION, f'{label}: wrong durable identity/version')
                    else:
                        require('durable' not in event, f'{label}: global shell event unexpectedly durable')
                ended, enqueued = batch[3], batch[4]
                require(ended['durable']['seq'] == started['durable']['seq'] + 1
                        and enqueued['durable']['seq'] == ended['durable']['seq'] + 1, f'{label}: result sequence gap')
                result = enqueued['data']
                inbox_id, notice = result['inboxID'], result['item']
                require(re.fullmatch(r'msg_[a-zA-Z0-9]+', inbox_id) and inbox_id not in pending_ids
                        and inbox_id != message_id, f'{label}: invalid synthetic receipt {inbox_id!r}')
                require(result['sessionID'] == SESSION and notice['type'] == 'synthetic' and notice['delivery'] == 'steer'
                        and notice['payload']['metadata']['shellID'] == identifier
                        and notice['payload']['metadata']['source'] == 'shell', f'{label}: wrong synthetic shell result')
                mappings[inbox_id] = '<notice-' + label + '>'
                pending_ids.append(inbox_id)
                record(label + '-events', batch)
                deadline = time.monotonic() + 5
                while time.monotonic() < deadline:
                    pending = call(None, 'GET', PATH + '/inbox')['body']['data']
                    if len(pending) == len(pending_ids):
                        break
                    time.sleep(.01)
                require([item['id'] for item in pending] == pending_ids, f'{label}: incomplete/duplicated pending results')
                receipt = pending[-1]
                require(receipt['sessionID'] == SESSION and type(receipt['time']['created']) is int
                        and {field: receipt[field] for field in ('type', 'delivery', 'payload')} == notice,
                        f'{label}: durable notice differs from SSE')
                record(label + '-inbox', pending)
                return identifier, ended, receipt

            def verify_oversize_output(identifier, ended, row, receipt):
                expected = OVERSIZE_HEAD + 'q' * OVERSIZE_BODY_SIZE + OVERSIZE_TAIL
                page = row['output']
                require(page == ended['data']['output'], 'oversize output: history and SSE pages differ')
                require(page['output'] == expected[:HISTORY_PAGE] and page['cursor'] == HISTORY_PAGE
                        and page['size'] == len(expected) and page['truncated'] is False,
                        'oversize output: wrong initial history page, cursor, size, or truncation flag')
                tail = call('oversize-retained-tail', 'GET',
                            f'/api/shell/{identifier}/output?cursor={page["cursor"]}&limit={HISTORY_PAGE}')
                require(tail['status'] == 200, 'oversize output: failed to page retained output')
                data = tail['body']['data']
                require(data['output'] == expected[HISTORY_PAGE:] and data['cursor'] == data['size'] == len(expected)
                        and data['truncated'] is False, 'oversize output: invalid retained tail')
                notice = receipt['payload']
                text = notice['text']
                require(notice['metadata']['truncated'] is True and OVERSIZE_HEAD in text
                        and OVERSIZE_TAIL in text and 'part of line 2 of 3 cut (1.1 MB)' in text
                        and len(text.encode()) < 53 << 10,
                        'oversize output: synthetic result lost exact cut marker, head, or tail')

            for label, command, extra, code in (
                ('printf', "printf 'stdout\\n'; printf 'stderr\\n' >&2", {'id': 'msg_direct_printf'}, 0),
                ('nonzero', "printf 'exit output\\n'; exit 7", {}, 7),
                ('empty-output', 'true', {}, 0),
                ('signal', 'kill -TERM $$', {}, None),
                ('quoted-command', 'printf \'%s\' \'<&>"λ\';\nprintf "\\n"', {}, 0),
                ('long-output', "printf 'head '; head -c 67777 /dev/zero | tr '\\000' z; printf ' tail'", {}, 0),
                ('line-limit', """awk 'BEGIN {for(i=1;i<=2501;i++) printf "LINE %d\\n",i}'""", {}, 0),
                ('oversize-output', OVERSIZE_COMMAND, {}, 0),
                ('null-id', "printf 'null ID\\n'", {'id': None}, 0),
                ('unknown-field', "printf 'unknown field\\n'", {'unknown': True}, 0),
                ('archived', "printf 'archived\\n'", {}, 0),
            ):
                if label == 'archived':
                    call('archive', 'PATCH', PATH, {'archived': True})
                start = len(frames)
                response = call(label, 'POST', PATH + '/shell', {'command': command, **extra})
                require(response == {'status': 204, 'media_type': None}, f'{label}: expected empty 204')
                identifier, ended, receipt = settle_events(label, start, extra.get('id'))
                history = call(label + '-history', 'GET', PATH + '/message?order=asc')
                row = history['body']['data'][-1]
                require(row['type'] == 'shell' and row['metadata'] == {'background': True} and row['command'] == command and row['status'] == 'exited', f'{label}: malformed typed shell row')
                require(row.get('exit') == code and 'signal' not in row, f'{label}: wrong exit in durable history')
                if label == 'oversize-output':
                    verify_oversize_output(identifier, ended, row, receipt)
            call('unarchive', 'PATCH', PATH, {'archived': False})
            start = len(frames)
            fault = []
            def held():
                try:
                    call('held-reply', 'POST', PATH + '/shell', {'id': 'msg_direct_held', 'command': "printf 'before\\n'; sleep 1; printf 'after\\n'"})
                except Exception as error:
                    fault.append(str(error))
            worker = threading.Thread(target=held)
            worker.start()
            deadline = time.monotonic() + 5
            while not any(e['type'] == 'session.shell.started' for e in frames[start:]):
                require(time.monotonic() < deadline, 'held shell never started')
                time.sleep(.01)
            call('held-active', 'GET', '/api/session/active')
            call('held-interrupt', 'POST', PATH + '/interrupt', {})
            worker.join(8)
            require(not worker.is_alive() and not fault, f'held shell request failed: {fault}')
            settle_events('held', start, 'msg_direct_held')
            history = call('held-history', 'GET', PATH + '/message?order=asc')
            require(history['body']['data'][-1]['output']['output'] == 'before\nafter\n', 'interrupt changed direct shell lifetime')

            # Stock launches a second process before failing its duplicate message insert.
            # Candidate may prevent this side effect, but must preserve 500 and one durable row.
            tail = workspace / 'duplicate-tail'
            start = len(frames)
            result = call('duplicate-id', 'POST', PATH + '/shell', {'id': 'msg_direct_printf', 'command': "printf 'duplicate side effect\\n' > duplicate-tail"})
            require(result['status'] == 500 and result.get('body', {}).get('_tag') == 'UnknownError', 'duplicate ID must retain stock HTTP 500 UnknownError')
            deadline = time.monotonic() + .5
            while time.monotonic() < deadline:
                time.sleep(.01)
            duplicate.update(events=stable(frames[start:]), tail=tail.read_text() if tail.exists() else None)
            rows = call('duplicate-history', 'GET', PATH + '/message?order=asc')['body']['data']
            require(len(rows) == len(history['body']['data']), 'duplicate ID appended a durable history record')
            require(not any('durable' in event for event in frames[start:]), 'duplicate ID emitted durable shell events')
            require(sum(row['id'] == 'msg_direct_printf' for row in rows) == 1, 'duplicate ID created more than one durable shell record')
            require([item['id'] for item in call('final-inbox', 'GET', PATH + '/inbox')['body']['data']] == pending_ids,
                    'duplicate ID appended a result notification')
            require(call('idle-after-shells', 'GET', '/api/session/active')['body']['data'] == {},
                    'direct shell notifications woke the idle session')
            require(not any(event['type'] in ('session.execution.started', 'session.inbox.delivered') for event in frames),
                    'direct shell notification unexpectedly started/delivered a turn')
            record('final-session', call(None, 'GET', PATH))
        finally:
            # Closing the socket unblocks the daemon reader when the server exits.
            stop.set()
            if connection.sock is not None:
                connection.sock.shutdown(socket.SHUT_RDWR)
            connection.close()


def collect_shell_selection(daemon, root, records):
    for label, spawn_error in (('missing-configured-shell', False), ('shell-start-error', True)):
        state = root / label
        env = isolated_environment(state)
        env['SHELL'] = '/bin/sh'
        workspace, *_ = prepare(state, env)
        shell = workspace / 'fixture-shell'
        if spawn_error:
            shell.write_text('#!/definitely/missing/session-shell\nexit 0\n')
            shell.chmod(0o700)
        env['OPENCODE_CONFIG_CONTENT'] = json.dumps({'shell': str(shell)})
        command = "printf 'fallback output'"
        with server(daemon, state, workspace, env) as (port, _, _):
            create = probe(port, 'POST', '/api/session', USER, {'id': SESSION}, password=PASSWORD)
            require(create['status'] == 200, f'{label}: fixture session creation failed')
            response = probe(port, 'POST', PATH + '/shell', USER, {'command': command}, password=PASSWORD)
            if spawn_error:
                require(response['status'] == 503 and response['body'] == {
                    '_tag': 'ServiceUnavailableError', 'service': 'shell',
                    'message': f'Command failed: {command}: failed to spawn {shell}: No such file or directory (os error 2)',
                }, f'{label}: unexpected spawn error {response!r}')
            else:
                require(response['status'] == 204, f'{label}: failed to select a fallback shell')
            history = probe(port, 'GET', PATH + '/message?order=asc', USER, password=PASSWORD)
            inbox = probe(port, 'GET', PATH + '/inbox', USER, password=PASSWORD)
            rows, pending = history['body']['data'], inbox['body']['data']
            require(len(rows) == (0 if spawn_error else 1) and len(pending) == 1,
                    f'{label}: incorrect durable writes')
            if rows:
                require(rows[0]['output']['output'] == 'fallback output', f'{label}: fallback output lost')
            if spawn_error:
                failure = pending[0]
                require(failure['type'] == 'synthetic' and failure['delivery'] == 'steer' and failure['payload'] == {
                    'text': f"User shell command failed to start:\n{command}\n\n{response['body']['message']}",
                    'description': command,
                    'metadata': {'source': 'shell', 'state': 'error'},
                }, f'{label}: missing synthetic failure notice')
            records[label] = {'response': normalize(response, {str(shell): '<configured-shell>'}),
                              'history_count': len(rows), 'pending_count': len(pending)}


def collect_environment(daemon, state, records):
    env = isolated_environment(state)
    env.update(SHELL='/bin/sh', OPENCODE_CONFIG_CONTENT='{"shell":"/bin/sh"}', FIXTURE_INHERITED='inherited')
    workspace, *_ = prepare(state, env)
    second = 'ses_environment_second'
    endpoint = PATH + '/environment'
    command = ('printf "%s|%s|%s|%s|%s" "$FIXTURE_VALUE" "$FIXTURE_OLD" '
               '"$FIXTURE_INHERITED" "$TERM" "$OPENCODE_TERMINAL"')

    def call(method, path, body=None, *, status=200, user=USER, label=None):
        response = probe(port, method, path, user, body, password=PASSWORD)
        require(response['status'] == status, f'{label or path}: expected {status}, got {response!r}')
        if label:
            records['environment-' + label] = response
        return response.get('body', {}).get('data')

    def create(session_id):
        call('POST', '/api/session', {'id': session_id})

    def replace(label, variables, path=endpoint):
        call('PUT', path, {'variables': variables}, status=204, label=label)

    def assert_output(label, actual, expected):
        require(actual == expected, f'{label}: got {actual!r}, want {expected!r}')
        records['environment-' + label] = actual

    def direct(label, expected, path=PATH):
        call('POST', path + '/shell', {'command': command}, status=204)
        messages = call('GET', path + '/message?order=asc')
        assert_output(label, messages[-1]['output']['output'], expected)

    def retained(label, expected, metadata):
        run = call('POST', '/api/shell', {'command': command, 'metadata': metadata})
        path = '/api/shell/' + run['id']
        deadline = time.monotonic() + 5
        while call('GET', path)['status'] == 'running':
            require(time.monotonic() < deadline, 'environment command did not finish')
            time.sleep(.01)
        assert_output(label, call('GET', path + '/output')['output'], expected)

    with server(daemon, state, workspace, env) as (port, _, _):
        create(SESSION)
        create(second)
        for label, path, body, status, user in (
            ('invalid-id', '/api/session/bad/environment', {'variables': {}}, 400, USER),
            ('missing-session', '/api/session/ses_missing/environment', {'variables': {}}, 404, USER),
            ('missing-map', endpoint, {}, 400, USER),
            ('invalid-map', endpoint, {'variables': []}, 400, USER),
            ('invalid-value', endpoint, {'variables': {'A/B': 1}}, 400, USER),
            ('unauthenticated', endpoint, {'variables': {}}, 401, None),
        ):
            call('PUT', path, body, status=status, user=user, label=label)
        inherited = '||inherited|xterm-256color|1'
        direct('inherited', inherited)
        replace('initial', {'FIXTURE_VALUE': 'λ=value', 'FIXTURE_OLD': 'present',
                            'TERM': 'other', 'OPENCODE_TERMINAL': 'other'})
        direct('replacement', 'λ=value|present||xterm-256color|1')
        retained('linked-shell', 'λ=value|present||xterm-256color|1', {'sessionID': SESSION})
        retained('unlinked-shell', inherited, {})
        direct('other-session', inherited, '/api/session/' + second)
        replace('update', {'FIXTURE_VALUE': 'updated'})
        direct('updated-output', 'updated|||xterm-256color|1')
        replace('empty', {})
        direct('empty-output', '|||xterm-256color|1')
        replace('before-delete', {'FIXTURE_VALUE': 'removed'})
        call('DELETE', PATH, status=204)
        create(SESSION)
        direct('reused-id', inherited)
        replace('before-restart', {'FIXTURE_VALUE': 'ephemeral'})
    with server(daemon, state, workspace, env) as (port, _, _):
        direct('after-restart', inherited)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--oracle', type=Path, required=True)
    parser.add_argument('--candidate', type=Path)
    parser.add_argument('--candidate-config', type=Path)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    if bool(args.candidate) != bool(args.candidate_config):
        parser.error('--candidate and --candidate-config must be supplied together')
    results, failures = {}, []
    with tempfile.TemporaryDirectory(prefix='opcode42-v2-session-shell-') as tmp:
        root = Path(tmp).resolve()
        sources = [('oracle', args.oracle, None)]
        if args.candidate:
            sources.append(('candidate', args.candidate, args.candidate_config))
        for label, binary, config in sources:
            daemon = select_daemon(binary, config, root)
            records, duplicate = {}, {}
            results[label] = {**daemon.evidence(), 'observations': records, 'duplicate_process_evidence': duplicate}
            try:
                collect(daemon, root / label, records, duplicate)
                collect_shell_selection(daemon, root / label, records)
                collect_environment(daemon, root / label / 'environment', records)
            except Exception as error:
                failures.append(f'{label}: {type(error).__name__}: {error}')
    if 'candidate' in results and not failures:
        left, right = (results[k]['observations'] for k in ('oracle', 'candidate'))
        for label in sorted(left.keys() | right.keys()):
            if left.get(label) != right.get(label):
                failures.append(label + ':\n' + '\n'.join(difflib.unified_diff(json.dumps(left.get(label), indent=2, sort_keys=True).splitlines(), json.dumps(right.get(label), indent=2, sort_keys=True).splitlines(), fromfile='oracle', tofile='candidate', lineterm='')))
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, 'intentional_difference': 'Candidate may prevent duplicate-ID process execution; HTTP 500 and one durable row are required. Process/tail evidence is disclosed separately.', 'failures': failures}, indent=2) + '\n')
    if failures:
        print('\n'.join(failures), file=sys.stderr)
        return 1
    print(f"Session-shell fixture passed {len(results['oracle']['observations'])} observations. Evidence: {args.output}")
    return 0

if __name__ == '__main__':
    sys.exit(main())
