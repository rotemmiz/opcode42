#!/usr/bin/env python3
"""Pair Android decision seeds and boundary probes against pinned OpenCode 2.4.5."""
import argparse
from copy import deepcopy
import difflib
import http.client
import json
from pathlib import Path
import sys
import tempfile

sys.dont_write_bytecode = True
from capture import ROOT, normalize
from released_process_fixture import isolated_environment
from v2_bootstrap_fixture import credential, prepare, server
from v2_daemon import select_daemon


def collect(daemon, state):
    env = isolated_environment(state)
    workspace, _, _, _, _, _, project = prepare(state, env)
    records = {}
    mappings = {str(workspace): '<workspace>', str(state): '<fixture>', project: '<project>'}
    seeds = json.loads((ROOT / 'fixtures/android-interactions-v2.4.5.json').read_text())['http']
    templates = {row['name']: row for row in seeds}

    def call(label, method, path, body=None):
        connection = http.client.HTTPConnection('127.0.0.1', port, timeout=5)
        headers = {'Authorization': f'Basic {credential()}', 'Accept': 'application/json'}
        if body is not None:
            headers['Content-Type'] = 'application/json'
        try:
            connection.request(method, path, body=json.dumps(body).encode() if body is not None else None, headers=headers)
            response = connection.getresponse()
            raw = response.read()
            media = response.getheader('Content-Type')
            result = {'status': response.status, 'media_type': media.split(';')[0] if media else None}
            if raw:
                try:
                    result['body'] = json.loads(raw)
                except ValueError:
                    result['body'] = raw.decode(errors='replace')
            # Saved-rule identifiers are generated even when request IDs are explicit.
            def saved_ids(value):
                if isinstance(value, dict):
                    if isinstance(value.get('id'), str) and value['id'].startswith('psv_'):
                        mappings.setdefault(value['id'], '<saved-rule-' + str(len([v for v in mappings.values() if v.startswith('<saved-rule-')])) + '>')
                    for child in value.values():
                        saved_ids(child)
                elif isinstance(value, list):
                    for child in value:
                        saved_ids(child)
            saved_ids(result)
            records[label] = normalize(result, mappings)
            return result.get('body', {})
        finally:
            connection.close()

    def replay(row):
        path = row['path'].replace('project_android_interactions', project)
        body = deepcopy(row['request'])
        if body is not None:
            body = json.loads(json.dumps(body).replace('/fixture/android-interactions', str(workspace)))
        return call(row['name'], row['method'], path, body)

    with server(daemon, state, workspace, env) as (port, pid, ready):
        if ready.get('body', {}).get('pid') != pid:
            raise RuntimeError(f'Wrong readiness process: {ready!r}')
        for row in seeds:
            if 'after-server-restart' in row['name']:
                continue
            result = replay(row)
            if row['name'].endswith('session-create'):
                data = result.get('data', {})
                if data.get('projectID'):
                    mappings[data['projectID']] = '<project>'
                # Explicit IDs are part of the Android seed and must be accepted.
                if data.get('id') != row['request']['id']:
                    raise RuntimeError(f"{row['name']}: seed session ID rejected: {result!r}")
        owner = '/api/session/ses_android_interactions_owner'
        other = '/api/session/ses_android_interactions_other'
        form = owner + '/form/frm_android_conditional'
        call('form-reply-repeat', 'POST', form + '/reply', templates['form-accepts-typed-answer']['request'])
        call('form-reply-conflict', 'POST', form + '/reply', {'answer': {'mode': 'quick', 'surfaces': ['android']}})
        call('form-cancel-after-answer', 'DELETE', form)
        call('form-wrong-owner-detail', 'GET', other + '/form/frm_android_conditional')
        call('form-wrong-owner-reply', 'POST', other + '/form/frm_android_conditional/reply', {'answer': {}})
        cancelled = owner + '/form/frm_android_cancelled'
        call('form-cancel-repeat', 'DELETE', cancelled)
        call('form-reply-after-cancel', 'POST', cancelled + '/reply', {'answer': {'approved': True}})
        call('form-create-duplicate', 'POST', owner + '/form', templates['form-create-conditional']['request'])
        for decision in ('once', 'deny', 'reject'):
            payload = deepcopy(templates['permission-create']['request'])
            payload.update(id='per_boundary_' + decision, resources=[str(workspace / (decision + '.txt'))], save=[str(workspace / (decision + '.txt'))])
            path = owner + '/permission/' + payload['id']
            call('permission-' + decision + '-create', 'POST', owner + '/permission', payload)
            call('permission-' + decision + '-reply', 'POST', path + '/reply', {'decision': decision})
            call('permission-' + decision + '-repeat-reply', 'POST', path + '/reply', {'decision': decision})
            payload['id'] += '_again'
            call('permission-' + decision + '-create-again', 'POST', owner + '/permission', payload)
        quick = deepcopy(templates['form-create-conditional']['request'])
        quick['id'] = 'frm_boundary_quick'
        call('form-quick-create', 'POST', owner + '/form', quick)
        call('form-quick-inactive-required-fields', 'POST', owner + '/form/' + quick['id'] + '/reply', {'answer': {'mode': 'quick', 'surfaces': ['android']}})
        call('form-quick-detail', 'GET', owner + '/form/' + quick['id'])
        call('saved-rules-before-restart', 'GET', '/api/permission/saved?projectID=' + project)
    with server(daemon, state, workspace, env) as (port, pid, ready):
        for row in seeds:
            if 'after-server-restart' in row['name']:
                replay(row)
        saved = call('saved-rules-before-update', 'GET', '/api/permission/saved?projectID=' + project)
        rules = saved.get('data', [])
        if len(rules) != 1 or not rules[0].get('id', '').startswith('psv_'):
            raise RuntimeError(f'Expected one saved rule after restart: {saved!r}')
        rule_path = '/api/permission/saved/' + rules[0]['id']
        call('saved-rule-update', 'PATCH', rule_path, {'resource': str(workspace / 'updated-review.txt')})
        call('saved-rules-after-update', 'GET', '/api/permission/saved?projectID=' + project)
        call('saved-rule-remove', 'DELETE', rule_path)
        call('saved-rule-remove-repeat', 'DELETE', rule_path)
        call('saved-rule-update-after-remove', 'PATCH', rule_path, {'action': 'write'})
        call('saved-rules-after-remove', 'GET', '/api/permission/saved?projectID=' + project)
    return records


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
    with tempfile.TemporaryDirectory(prefix='opcode42-v2-decisions-') as tmp:
        root = Path(tmp).resolve()
        sources = [('oracle', args.oracle, None)]
        if args.candidate:
            sources.append(('candidate', args.candidate, args.candidate_config))
        for label, binary, config in sources:
            daemon = select_daemon(binary, config, root)
            results[label] = {**daemon.evidence(), 'observations': collect(daemon, root / label)}
    if 'candidate' in results:
        left, right = (results[label]['observations'] for label in ('oracle', 'candidate'))
        for label in sorted(set(left) | set(right)):
            if left.get(label) != right.get(label):
                diff = '\n'.join(difflib.unified_diff(json.dumps(left.get(label), indent=2, sort_keys=True).splitlines(), json.dumps(right.get(label), indent=2, sort_keys=True).splitlines(), fromfile='oracle', tofile='candidate', lineterm=''))
                failures.append(f'{label}:\n{diff}')
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps({**results, 'failures': failures}, indent=2, ensure_ascii=False) + '\n')
    if failures:
        print('\n'.join(failures), file=sys.stderr)
        return 1
    print(f"Decision fixture passed {len(results['oracle']['observations'])} probes. Evidence: {args.output}")
    return 0

if __name__ == '__main__':
    sys.exit(main())
