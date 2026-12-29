#!/usr/bin/env python3
"""Compare persistent PTY HTTP operations with and without the pinned helper."""

import argparse
import difflib
import json
from pathlib import Path
import secrets
import sys
import tempfile
import time
from urllib.parse import quote, urlencode

sys.dont_write_bytecode = True
from capture import ROOT, probe
sys.path.insert(0, str(ROOT.parents[1] / 'android' / 'e2e'))
from restart_process_fixture import available_port, restart_environment, restart_server
from v2_daemon import select_daemon

TTL_HEADER = {'X-Opencode-Ticket': '1'}
UNOWNED = 'ses_wire_unowned'
OTHER = 'ses_wire_other'
EXPERIMENTAL = '/api/experimental'
PTY = EXPERIMENTAL + '/persistent-pty'
OWNER = EXPERIMENTAL + f'/session/{UNOWNED}/terminal'
SIBLING = EXPERIMENTAL + f'/session/{OTHER}/terminal'
SCRIPT = r"""while [ ! -f "$OC42_PTY_READY" ]; do sleep 0.02; done; stty -echo; printf 'ROW-A\n\nROW-C\n'; exec cat"""


def run(daemon, state, available):
    workspace = state / 'workspace'
    home = state / 'home'
    port = available_port()
    pw = secrets.token_urlsafe(24)
    env = restart_environment(home, workspace, daemon.settings, None, pw)
    if not available:
        env['OPENCODE_PTY_BIN' if daemon.source == 'pinned-release' else 'OPCODE42_PTY_HELPER'] = str(state / 'missing-helper')
    ptys = []
    result = []
    sanitized = {str(state): '<state>', quote(str(state), safe=''): '<state>', pw: '<secret>'}
    def normalize(value):
        if isinstance(value, dict):
            output = {}
            for key, member in value.items():
                if key == 'pid' and isinstance(member, int) and member != 0:
                    output[key] = '<pid>'
                elif key == 'checkpoint' and isinstance(member, str):
                    output[key] = '<nonempty base64>' if member else ''
                elif key == 'ticket' and isinstance(member, str):
                    output[key] = '<ticket>'
                else:
                    output[key] = normalize(member)
            return output
        if isinstance(value, list):
            return [normalize(element) for element in value]
        if isinstance(value, str):
            for raw, replacement in sanitized.items():
                value = value.replace(raw, replacement)
        return value
    def call(name, method, path, payload=None, *, headers=None, user='opencode', record=True):
        observed = probe(port, method, path, user, payload, password=pw, extra_headers=headers)
        if record:
            result.append({'name': name, 'method': method, 'path': normalize(path), **normalize(observed)})
        return observed
    def create(name, body, path=OWNER):
        observed = call(name, 'POST', path, body, record=False)
        if observed.get('status') == 200:
            pty = observed['body']['data']['id']
            ptys.append(pty)
            sanitized[pty] = f'<terminal-{len(ptys)}>'
        result.append({'name': name, 'method':'POST','path':normalize(path), **normalize(observed)})
        return observed.get('body', {}).get('data')
    missing = PTY + '/pty_persistent_9999'
    invalid_scope = {'X-Opencode-Directory': str(state / 'missing-location')}
    barrier = state / 'pty-ready'
    valid = {'command': '/bin/sh', 'args': ['-c', SCRIPT], 'title': 'Wire terminal',
             'env': {'OC42_PTY_READY': str(barrier)}}
    with restart_server(daemon.binary, daemon.settings, port, workspace, env, pw, state/'server.log'):
        try:
            call('unknown-session-stock', 'GET', f'/api/session/{UNOWNED}')
            call('empty-list', 'GET', OWNER, headers=invalid_scope)
            call('empty-read', 'GET', OWNER+'/read')
            call('invalid-session', 'GET', EXPERIMENTAL+'/session/invalid/terminal')
            call('ordinary-pty-id-here', 'GET', PTY+'/pty_ordinary')
            call('invalid-pty-id', 'GET', PTY+'/invalid')
            call('missing-persistent-pty', 'GET', missing)
            call('missing-update', 'PUT', missing, {})
            call('missing-snapshot', 'GET', missing+'/snapshot')
            call('missing-delete', 'DELETE', missing)
            call('missing-token-with-header', 'POST', missing+'/connect-token', headers=TTL_HEADER)
            call('missing-token-no-header', 'POST', missing+'/connect-token')
            call('missing-token-no-auth', 'POST', missing+'/connect-token', headers=TTL_HEADER, user=None)
            call('bare-connect-no-upgrade', 'GET', missing+'/connect')
            call('empty-shutdown', 'POST', PTY+'/shutdown')
            # Empty handoff response is cached. Keep the enabled branch free for handoff after create.
            if not available:
                call('empty-handoff', 'POST', PTY+'/handoff')
            for value in ('0','65536','1.5','invalid','-1','65535','0x2','1.0',''):
                call('read-lines-'+repr(value), 'GET', OWNER+'/read?'+urlencode({'lines':value}))
            call('read-lines-duplicate', 'GET', OWNER+'/read?lines=1&lines=2')
            call('create-cwd-missing', 'POST', OWNER, {**valid,'cwd':'missing'})
            (workspace/'sample-file').write_text('sample')
            call('create-cwd-file', 'POST', OWNER, {**valid,'cwd':'sample-file'})
            invalid = [('args', {'title': 'n', 'env': {}}), ('env', {'title': 'n', 'args': []}),
                       ('title', {'env': {}, 'args': []}), ('empty-grid', {**valid, 'size': {'rows': 0, 'cols': 1}})]
            for name, body in invalid:
                call('create-invalid-'+name, 'POST', OWNER, body)
            if not available:
                call('missing-helper-create','POST',OWNER,{**valid,'cwd':'.'})
                call('list-after-missing-helper','GET',OWNER)
                return result
            first = create('create-defaults-unknown-session', valid)
            second = create('create-relative-cwd-scoped-bad-location', {**valid,'cwd':'.','title':'Second','size':{'rows':5,'cols':33}},
                         OWNER+'?'+urlencode({'location[directory]':str(state/'also-missing')}))
            if not first or not second:
                raise RuntimeError('could not create released fixtures')
            main = PTY + '/' + first['id']
            other = PTY + '/' + second['id']
            barrier.touch()
            for target in (main, other):
                deadline = time.monotonic() + 4
                while time.monotonic() < deadline:
                    response = call('wait-output', 'GET', target + '/snapshot', record=False)
                    if 'ROW-C' in response.get('body', {}).get('data', {}).get('text', ''):
                        break
                    time.sleep(0.04)
                else:
                    raise RuntimeError('waiting for retained terminal output')
            call('list-owner', 'GET', OWNER)
            call('list-other', 'GET', SIBLING)
            call('get-global-ignores-location', 'GET', main, headers=invalid_scope)
            alias = main.replace(first['id'], first['id'].replace('pty_persistent_', 'pty_persistent_0'))
            sanitized[alias.rsplit('/', 1)[-1]] = '<terminal-1-leading-zero>'
            call('id-alias-leading-zero', 'GET', alias)
            call('snapshot-shape', 'GET', main+'/snapshot')
            call('read-after-snapshot-still-null', 'GET', OWNER+'/read')
            call('update-title-only', 'PUT', main, {'title':'Renamed'})
            call('read-after-rename-still-null', 'GET', OWNER+'/read')
            call('update-title-empty', 'PUT', main, {'title':''})
            call('update-title-null', 'PUT', main, {'title':None})
            call('update-empty', 'PUT', main, {})
            call('update-size-without-attachment', 'PUT', main, {'size':{'rows':5,'cols':32}})
            call('read-after-resize-default', 'GET', OWNER+'/read')
            call('read-after-resize-one', 'GET', OWNER+'/read?lines=1')
            call('read-after-resize-six', 'GET', OWNER+'/read?lines=6')
            call('read-other-after-resize', 'GET', SIBLING+'/read')
            call('update-size-missing-attachment', 'PUT', other, {'size':{'rows':4,'cols':32},'attachmentID':'unknown-controller'})
            call('read-after-rejected-resize', 'GET', OWNER+'/read')
            call('token-global-shape','POST',main+'/connect-token',headers={**invalid_scope, **TTL_HEADER})
            call('token-origin-rejected','POST',main+'/connect-token',headers={**TTL_HEADER,'Origin':'https://unconfigured.invalid'})
            call('connect-bad-cursor','GET',main+'/connect?cursor=-1')
            call('connect-bad-ticket','GET',main+'/connect?ticket=missing',user=None)
            call('delete-selected','DELETE',main)
            call('read-after-delete','GET',OWNER+'/read')
            call('get-after-delete','GET',main)
            prepared = call('handoff-running', 'POST', PTY + '/handoff', record=False)['body']['handoff']
            if (not Path(prepared['directory']).is_relative_to(state) or not prepared['instanceID']
                    or not prepared['ticket'] or prepared['expiresAt'] <= time.time() * 1000):
                raise RuntimeError('invalid prepared handoff')
            retry = call('handoff-retry', 'POST', PTY + '/handoff', record=False)['body']['handoff']
            if retry != prepared:
                raise RuntimeError('handoff retry changed the prepared ticket')
            result.append({'name': 'handoff', 'fields': sorted(prepared), 'repeat': True})
            call('shutdown','POST',PTY+'/shutdown')
            call('shutdown-clears-list','GET',OWNER)
        finally:
            call('safety-shutdown', 'POST', PTY+'/shutdown',record=False)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--oracle', type=Path, required=True)
    parser.add_argument('--candidate', type=Path, required=True)
    parser.add_argument('--candidate-config', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    results = {}
    with tempfile.TemporaryDirectory(prefix='oc42-persistent-wire-audit-') as state:
        state = Path(state).resolve()
        for label, binary, config in (('oracle', args.oracle, None), ('candidate', args.candidate, args.candidate_config)):
            daemon = select_daemon(binary, config, state)
            results[label] = {'daemon': daemon.evidence()}
            for name, mode in (('available', True), ('missing_binary', False)):
                sibling = state / label / name
                sibling.mkdir(parents=True)
                results[label][name] = run(daemon, sibling, mode)

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(results, ensure_ascii=False, indent=2) + '\n')
    paired = 0
    for mode in ('available', 'missing_binary'):
        oracle = results['oracle'][mode]
        candidate = results['candidate'][mode]
        paired += len(oracle)
        if oracle != candidate:
            diff = difflib.unified_diff(json.dumps(oracle, indent=2, sort_keys=True).splitlines(),
                                        json.dumps(candidate, indent=2, sort_keys=True).splitlines(),
                                        fromfile=f'oracle/{mode}', tofile=f'candidate/{mode}', lineterm='')
            print('\n'.join(diff), file=sys.stderr)
            return 1
    print(f'Persistent PTY HTTP fixture passed {paired} observations. Evidence: {args.output}')
    return 0

if __name__ == '__main__':
    sys.exit(main())
