#!/usr/bin/env python3
"""Unit tests for scripts/selfhost/demo.py without requiring a Docker daemon."""
import contextlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import secrets
import shutil
import stat
import subprocess
import sys
import tempfile
import threading
import traceback
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'scripts' / 'selfhost'))
import demo  # noqa: E402


class FakeCortexState:
    def __init__(self, root, inbox_id='11111111-2222-3333-4444-555555555555'):
        self.root = Path(root)
        self.inbox_id = inbox_id
        self.override_loaded = False
        self.seeded = False
        self.threads = []
        self.poll_delay_calls = 0
        self.debug_status_for_agent = 403
        self.sessions = {}
        self.mcp_calls = []
        self.debug_calls = []
        self.lock = threading.Lock()

    def _keys(self):
        env_path = self.root / '.env'
        owner_key = ''
        if env_path.exists():
            owner_key = demo.parse_env_file(env_path.read_text(encoding='utf-8')).get('NERVE_API_KEY', '')
        agent_key = ''
        config_path = self.root / '.nerve-demo' / 'demo-cortex.yaml'
        if self.override_loaded and config_path.exists():
            text = config_path.read_text(encoding='utf-8')
            agent_key_path = self.root / '.nerve-demo' / 'agent.key'
            if agent_key_path.exists():
                candidate = agent_key_path.read_text(encoding='utf-8').strip()
                if demo.demo_config_matches(text, self.inbox_id, candidate):
                    agent_key = candidate
        return owner_key, agent_key


def start_fake_cortex(state):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format, *args):
            return

        def _bearer(self):
            auth = self.headers.get('Authorization', '')
            if auth.startswith('Bearer '):
                return auth[len('Bearer '):]
            return ''

        def _send_json(self, status, payload, headers=None):
            raw = json.dumps(payload).encode('utf-8')
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(raw)))
            if headers:
                for key, value in headers.items():
                    self.send_header(key, value)
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self):
            if self.path != '/debug':
                self.send_response(404)
                self.end_headers()
                return
            token = self._bearer()
            with state.lock:
                owner_key, agent_key = state._keys()
                state.debug_calls.append(token)
                if owner_key and secrets.compare_digest(token, owner_key):
                    status = 200
                elif agent_key and secrets.compare_digest(token, agent_key):
                    status = state.debug_status_for_agent
                else:
                    status = 401
            self.send_response(status)
            self.send_header('Content-Length', '0')
            self.end_headers()

        def do_POST(self):
            if self.path != '/mcp':
                self.send_response(404)
                self.end_headers()
                return
            length = int(self.headers.get('Content-Length', '0'))
            body = json.loads(self.rfile.read(length).decode('utf-8'))
            token = self._bearer()
            with state.lock:
                owner_key, agent_key = state._keys()
                if owner_key and secrets.compare_digest(token, owner_key):
                    role = 'owner'
                elif agent_key and secrets.compare_digest(token, agent_key):
                    role = 'agent'
                else:
                    self._send_json(401, {'error': 'unauthorized'})
                    return

                method = body.get('method')
                req_id = body.get('id')
                params = body.get('params') or {}
                state.mcp_calls.append((role, method, params))

                if method == 'initialize':
                    session_id = 'sess-' + secrets.token_hex(8)
                    state.sessions[session_id] = role
                    self._send_json(
                        200,
                        {
                            'jsonrpc': '2.0',
                            'id': req_id,
                            'result': {
                                'protocolVersion': demo.MCP_PROTOCOL_VERSION,
                                'capabilities': {'tools': {}, 'resources': {}},
                            },
                        },
                        headers={'MCP-Session-Id': session_id},
                    )
                    return

                session_id = self.headers.get('MCP-Session-Id', '')
                if state.sessions.get(session_id) != role:
                    self._send_json(
                        200,
                        {'jsonrpc': '2.0', 'id': req_id, 'error': {'code': -32000, 'message': 'invalid session'}},
                    )
                    return

                if method == 'resources/read' and params.get('uri') == 'email://inboxes':
                    self._send_json(
                        200,
                        {'jsonrpc': '2.0', 'id': req_id, 'result': {'inbox_ids': [state.inbox_id]}},
                    )
                    return

                if method == 'tools/call' and params.get('name') == 'list_threads':
                    args = params.get('arguments') or {}
                    if args.get('inbox_id') != state.inbox_id:
                        self._send_json(
                            200,
                            {'jsonrpc': '2.0', 'id': req_id, 'error': {'code': -32000, 'message': 'forbidden inbox'}},
                        )
                        return
                    if state.seeded and not state.threads:
                        if state.poll_delay_calls > 0:
                            state.poll_delay_calls -= 1
                        else:
                            state.threads = [
                                {'ID': 't-1', 'InboxID': state.inbox_id, 'Subject': 'Critical server outage'},
                                {'ID': 't-2', 'InboxID': state.inbox_id, 'Subject': 'Invoice request'},
                            ]
                    self._send_json(
                        200,
                        {'jsonrpc': '2.0', 'id': req_id, 'result': {'threads': list(state.threads)}},
                    )
                    return

                self._send_json(
                    200,
                    {'jsonrpc': '2.0', 'id': req_id, 'error': {'code': -32601, 'message': 'unknown method'}},
                )

    server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def make_workspace(tmp_dir):
    root = Path(tmp_dir)
    (root / 'configs' / 'dev').mkdir(parents=True)
    shutil.copy2(ROOT / 'configs' / 'dev' / 'cortex.yaml', root / 'configs' / 'dev' / 'cortex.yaml')
    shutil.copy2(ROOT / 'docker-compose.yml', root / 'docker-compose.yml')
    return root


class DemoScriptTest(unittest.TestCase):
    def _make_docker_mock(self, state, commands):
        def fake_run(command, env=None, cwd=None, stdout=None, stderr=None, timeout=None):
            commands.append(list(command))
            if command[:2] == ['docker', 'compose']:
                if '.nerve-demo/docker-compose.demo.yml' in command and 'up' in command:
                    # Only mark override loaded once demo-cortex.yaml exists and is mounted.
                    override_path = state.root / '.nerve-demo' / 'docker-compose.demo.yml'
                    if override_path.exists() and '/run/nerve/demo-cortex.yaml' in override_path.read_text(encoding='utf-8'):
                        with state.lock:
                            state.override_loaded = True
                if 'exec' in command and '/app/neuralmail' in command and 'seed' in command:
                    with state.lock:
                        state.seeded = True
            return subprocess.CompletedProcess(command, 0, b'ok\n', b'')

        return fake_run

    def test_clean_run_creates_private_files_seeds_and_hides_secrets(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_workspace(tmp)
            state = FakeCortexState(root)
            state.poll_delay_calls = 1
            server = start_fake_cortex(state)
            self.addCleanup(server.shutdown)
            self.addCleanup(server.server_close)

            commands = []
            output = io.StringIO()
            env = {
                'PATH': os.environ.get('PATH', ''),
                'NERVE_HTTP_PORT': str(server.server_port),
                'NERVE_VIEWER_PORT': '18025',
            }
            with patch.object(demo.subprocess, 'run', side_effect=self._make_docker_mock(state, commands)):
                info = demo.run_demo(
                    root=root,
                    environ=env,
                    thread_timeout=5,
                    seed_timeout=5,
                    poll_interval=0.01,
                    stdout=output,
                )

            env_path = root / '.env'
            demo_dir = root / '.nerve-demo'
            agent_key_path = demo_dir / 'agent.key'
            demo_cfg_path = demo_dir / 'demo-cortex.yaml'
            override_path = demo_dir / 'docker-compose.demo.yml'

            # Verify strict file permissions (.nerve-demo/ is 0700 for host isolation;
            # demo-cortex.yaml is 0644 inside it so non-root cortex can read the bind mount on Linux).
            self.assertEqual(stat.S_IMODE(env_path.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE(demo_dir.stat().st_mode), 0o700)
            self.assertEqual(stat.S_IMODE(agent_key_path.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE(demo_cfg_path.stat().st_mode), 0o644)
            self.assertEqual(stat.S_IMODE(override_path.stat().st_mode), 0o600)

            env_values = demo.parse_env_file(env_path.read_text(encoding='utf-8'))
            for key in demo.REQUIRED_ENV_KEYS:
                self.assertEqual(len(env_values[key]), 64, key)
            agent_key = agent_key_path.read_text(encoding='utf-8').strip()
            self.assertEqual(len(agent_key), 64)
            self.assertNotEqual(agent_key, env_values['NERVE_API_KEY'])

            # Verify generated demo-cortex.yaml content.
            cfg_text = demo_cfg_path.read_text(encoding='utf-8')
            self.assertIn('poll_interval: 5s', cfg_text)
            self.assertIn('local_api_keys:', cfg_text)
            self.assertIn(agent_key, cfg_text)
            self.assertIn(state.inbox_id, cfg_text)
            self.assertIn('allow_outbound: false', cfg_text)
            self.assertIn('host: "mailpit"', cfg_text)
            self.assertIn('port: 1025', cfg_text)
            self.assertTrue(demo.demo_config_matches(cfg_text, state.inbox_id, agent_key))

            # Verify docker-compose.demo.yml content.
            override_text = override_path.read_text(encoding='utf-8')
            self.assertIn('NERVE_CONFIG: /run/nerve/demo-cortex.yaml', override_text)
            self.assertIn('./.nerve-demo/demo-cortex.yaml:/run/nerve/demo-cortex.yaml:ro', override_text)
            self.assertNotIn('image:', override_text)

            # Verify compose commands: initial build up, apply override to cortex, and Stalwart seed.
            self.assertEqual(
                commands[0],
                ['docker', 'compose', '-f', 'docker-compose.yml', '--profile', 'full', 'up', '-d', '--build', '--wait'],
            )
            self.assertEqual(
                commands[1],
                [
                    'docker', 'compose', '-f', 'docker-compose.yml', '-f', '.nerve-demo/docker-compose.demo.yml',
                    '--profile', 'full', 'up', '-d', '--wait', 'cortex',
                ],
            )
            self.assertEqual(
                commands[2],
                [
                    'docker', 'compose', '-f', 'docker-compose.yml', '-f', '.nerve-demo/docker-compose.demo.yml',
                    'exec', '-T', '-e', 'NERVE_SMTP_HOST=stalwart', '-e', 'NERVE_SMTP_PORT=25',
                    'cortex', '/app/neuralmail', 'seed',
                ],
            )

            # Verify list_threads was called ONLY with the agent key, and /debug checked the agent key.
            list_roles = [role for role, method, params in state.mcp_calls if method == 'tools/call' and params.get('name') == 'list_threads']
            self.assertGreaterEqual(len(list_roles), 2)
            self.assertTrue(all(role == 'agent' for role in list_roles))
            self.assertEqual(state.debug_calls, [agent_key])

            # Verify stdout summary content and ZERO leaked secrets.
            rendered = output.getvalue()
            self.assertEqual(info['thread_count'], 2)
            self.assertEqual(info['first_subject'], 'Critical server outage')
            self.assertIn(state.inbox_id, rendered)
            self.assertIn('Critical server outage', rendered)
            self.assertIn(f'http://127.0.0.1:{server.server_port}/mcp', rendered)
            self.assertIn('http://127.0.0.1:18025', rendered)
            self.assertIn('.nerve-demo/agent.key', rendered)
            self.assertIn('$(cat .nerve-demo/agent.key)', rendered)
            self.assertIn('Mailpit', rendered)
            for secret in (*env_values.values(), agent_key):
                self.assertNotIn(secret, rendered)

    def test_repeat_run_preserves_env_and_agent_key_and_skips_seed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_workspace(tmp)
            owner_key = secrets.token_hex(32)
            pg_pw = secrets.token_hex(32)
            stalwart_pw = secrets.token_hex(32)
            agent_key = secrets.token_hex(32)

            env_bytes = (
                f'# user custom comment\n'
                f'NERVE_API_KEY={owner_key}\n'
                f'POSTGRES_PASSWORD={pg_pw}\n'
                f'STALWART_PASSWORD={stalwart_pw}\n'
                f'NERVE_VIEWER_PORT=19025\n'
            ).encode('utf-8')
            env_path = root / '.env'
            env_path.write_bytes(env_bytes)
            os.chmod(env_path, 0o600)

            demo_dir = root / '.nerve-demo'
            demo_dir.mkdir(mode=0o700)
            agent_key_bytes = (agent_key + '\n').encode('utf-8')
            agent_key_path = demo_dir / 'agent.key'
            agent_key_path.write_bytes(agent_key_bytes)
            os.chmod(agent_key_path, 0o600)

            state = FakeCortexState(root)
            state.seeded = True
            state.threads = [{'ID': 't-existing', 'InboxID': state.inbox_id, 'Subject': 'Existing thread'}]

            base_cfg = (root / 'configs' / 'dev' / 'cortex.yaml').read_text(encoding='utf-8')
            cfg_text = demo.render_demo_cortex_config(base_cfg, state.inbox_id, agent_key)
            cfg_path = demo_dir / 'demo-cortex.yaml'
            cfg_path.write_text(cfg_text, encoding='utf-8')
            os.chmod(cfg_path, 0o600)

            override_text = demo.render_compose_override(demo_image='', include_config=True)
            override_path = demo_dir / 'docker-compose.demo.yml'
            override_path.write_text(override_text, encoding='utf-8')
            os.chmod(override_path, 0o600)

            server = start_fake_cortex(state)
            self.addCleanup(server.shutdown)
            self.addCleanup(server.server_close)

            commands = []
            output = io.StringIO()
            with patch.object(demo.subprocess, 'run', side_effect=self._make_docker_mock(state, commands)):
                demo.run_demo(
                    root=root,
                    environ={'PATH': os.environ.get('PATH', ''), 'NERVE_HTTP_PORT': str(server.server_port)},
                    thread_timeout=5,
                    seed_timeout=5,
                    poll_interval=0.01,
                    stdout=output,
                )

            # Byte-for-byte preservation.
            self.assertEqual(env_path.read_bytes(), env_bytes)
            self.assertEqual(agent_key_path.read_bytes(), agent_key_bytes)
            self.assertEqual(cfg_path.read_text(encoding='utf-8'), cfg_text)

            # Existing override passed immediately on initial up; no seed command invoked.
            self.assertEqual(len(commands), 1)
            self.assertEqual(
                commands[0],
                [
                    'docker', 'compose', '-f', 'docker-compose.yml', '-f', '.nerve-demo/docker-compose.demo.yml',
                    '--profile', 'full', 'up', '-d', '--build', '--wait',
                ],
            )
            self.assertFalse(any('seed' in cmd for cmd in commands))
            self.assertIn('http://127.0.0.1:19025', output.getvalue())
            self.assertIn('Existing thread', output.getvalue())
            for secret in (owner_key, pg_pw, stalwart_pw, agent_key):
                self.assertNotIn(secret, output.getvalue())

    def test_refuses_when_agent_key_equals_owner_key(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_workspace(tmp)
            shared = secrets.token_hex(32)
            (root / '.env').write_text(
                f'NERVE_API_KEY={shared}\nPOSTGRES_PASSWORD={secrets.token_hex(32)}\nSTALWART_PASSWORD={secrets.token_hex(32)}\n',
                encoding='utf-8',
            )
            demo_dir = root / '.nerve-demo'
            demo_dir.mkdir(mode=0o700)
            (demo_dir / 'agent.key').write_text(shared + '\n', encoding='utf-8')

            with patch.object(demo.subprocess, 'run') as runner:
                with self.assertRaises(RuntimeError) as ctx:
                    demo.run_demo(root=root, environ={'PATH': ''}, stdout=io.StringIO())
                runner.assert_not_called()
            self.assertIn('distinct', str(ctx.exception))
            self.assertNotIn(shared, str(ctx.exception))

    def test_secret_redaction_on_subprocess_failure(self):
        secret_map = {
            'NERVE_API_KEY': secrets.token_hex(32),
            'POSTGRES_PASSWORD': secrets.token_hex(32),
            'STALWART_PASSWORD': secrets.token_hex(32),
            'AGENT_KEY': secrets.token_hex(32),
        }
        secret_values = tuple(secret_map.values())
        joined = ' '.join(secret_values).encode('utf-8')
        command = ['docker', 'compose', 'up', '-d']

        cases = {
            'nonzero': subprocess.CompletedProcess(command, 1, b'', b'boom ' + joined),
            'truncate_boundary': subprocess.CompletedProcess(command, 1, b'', joined + b'x' * 3980),
            'timeout': subprocess.TimeoutExpired(command, 900, output=joined, stderr=joined),
            'spawn': OSError(5, joined.decode('utf-8'), ' '.join(command)),
            'called_process': subprocess.CalledProcessError(1, command, output=joined, stderr=joined),
        }
        for kind, outcome in cases.items():
            with self.subTest(kind=kind):
                kwargs = {'side_effect': outcome} if isinstance(outcome, Exception) else {'return_value': outcome}
                buf = io.StringIO()
                with patch.object(demo.subprocess, 'run', **kwargs), contextlib.redirect_stdout(buf), contextlib.redirect_stderr(buf):
                    try:
                        demo.run_command(command, {}, secret_values=secret_values)
                    except RuntimeError as err:
                        print(f'ERROR: {err}')
                        traceback.print_exc()
                    else:
                        self.fail('Expected RuntimeError')
                rendered = buf.getvalue()
                for secret in secret_values:
                    self.assertNotIn(secret, rendered)
                    self.assertNotIn(secret[-20:], rendered)

        # Also test full run_demo failure path when docker compose fails with all 4 secrets in stderr.
        with tempfile.TemporaryDirectory() as tmp:
            root = make_workspace(tmp)
            (root / '.env').write_text(
                f'NERVE_API_KEY={secret_map["NERVE_API_KEY"]}\n'
                f'POSTGRES_PASSWORD={secret_map["POSTGRES_PASSWORD"]}\n'
                f'STALWART_PASSWORD={secret_map["STALWART_PASSWORD"]}\n',
                encoding='utf-8',
            )
            demo_dir = root / '.nerve-demo'
            demo_dir.mkdir(mode=0o700)
            (demo_dir / 'agent.key').write_text(secret_map['AGENT_KEY'] + '\n', encoding='utf-8')

            failed = subprocess.CompletedProcess(command, 1, b'', b'err=' + joined)
            with patch.object(demo.subprocess, 'run', return_value=failed):
                with self.assertRaises(RuntimeError) as ctx:
                    demo.run_demo(root=root, environ={'PATH': ''}, stdout=io.StringIO())
            msg = str(ctx.exception)
            self.assertIn('[redacted]', msg)
            for secret in secret_values:
                self.assertNotIn(secret, msg)
                self.assertNotIn(secret[-20:], msg)

    def test_prebuilt_image_mode_omits_build_and_writes_image_override(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_workspace(tmp)
            compose_before = (root / 'docker-compose.yml').read_bytes()
            state = FakeCortexState(root)
            server = start_fake_cortex(state)
            self.addCleanup(server.shutdown)
            self.addCleanup(server.server_close)

            commands = []
            image_ref = 'ghcr.io/example/nerve-runtime:v0.9.0'
            env = {
                'PATH': os.environ.get('PATH', ''),
                'NERVE_HTTP_PORT': str(server.server_port),
                'NERVE_DEMO_IMAGE': image_ref,
            }
            with patch.object(demo.subprocess, 'run', side_effect=self._make_docker_mock(state, commands)):
                demo.run_demo(
                    root=root,
                    environ=env,
                    thread_timeout=5,
                    seed_timeout=5,
                    poll_interval=0.01,
                    stdout=io.StringIO(),
                )

            # Never modify base docker-compose.yml.
            self.assertEqual((root / 'docker-compose.yml').read_bytes(), compose_before)

            # --build must never appear; override file must include image: and config mount.
            for cmd in commands:
                self.assertNotIn('--build', cmd)
            self.assertIn('.nerve-demo/docker-compose.demo.yml', commands[0])
            self.assertIn('--no-build', commands[0])

            override_text = (root / '.nerve-demo' / 'docker-compose.demo.yml').read_text(encoding='utf-8')
            self.assertIn(f'image: "{image_ref}"', override_text)
            self.assertIn('NERVE_CONFIG: /run/nerve/demo-cortex.yaml', override_text)

    def test_refuses_when_debug_endpoint_does_not_return_403_for_agent_key(self):
        for bad_status in (200, 204, 401, 404, 500):
            with self.subTest(debug_status=bad_status), tempfile.TemporaryDirectory() as tmp:
                root = make_workspace(tmp)
                state = FakeCortexState(root)
                state.debug_status_for_agent = bad_status
                server = start_fake_cortex(state)
                self.addCleanup(server.shutdown)
                self.addCleanup(server.server_close)

                commands = []
                output = io.StringIO()
                with patch.object(demo.subprocess, 'run', side_effect=self._make_docker_mock(state, commands)):
                    with self.assertRaises(RuntimeError) as ctx:
                        demo.run_demo(
                            root=root,
                            environ={'PATH': '', 'NERVE_HTTP_PORT': str(server.server_port)},
                            thread_timeout=5,
                            seed_timeout=5,
                            poll_interval=0.01,
                            stdout=output,
                        )
                self.assertIn('403', str(ctx.exception))
                self.assertIn(str(bad_status), str(ctx.exception))
                self.assertEqual(output.getvalue(), '')
                agent_key = (root / '.nerve-demo' / 'agent.key').read_text(encoding='utf-8').strip()
                self.assertNotIn(agent_key, str(ctx.exception))

    def test_existing_env_missing_required_key_fails_without_echoing_values(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_workspace(tmp)
            owner_key = secrets.token_hex(32)
            (root / '.env').write_text(f'NERVE_API_KEY={owner_key}\nPOSTGRES_PASSWORD=\n', encoding='utf-8')
            with self.assertRaises(RuntimeError) as ctx:
                demo.run_demo(root=root, environ={'PATH': ''}, stdout=io.StringIO())
            msg = str(ctx.exception)
            self.assertIn('POSTGRES_PASSWORD', msg)
            self.assertIn('STALWART_PASSWORD', msg)
            self.assertNotIn(owner_key, msg)

    def test_repeat_run_regenerates_config_when_inbox_changes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_workspace(tmp)
            owner_key = secrets.token_hex(32)
            agent_key = secrets.token_hex(32)
            (root / '.env').write_text(
                f'NERVE_API_KEY={owner_key}\nPOSTGRES_PASSWORD={secrets.token_hex(32)}\nSTALWART_PASSWORD={secrets.token_hex(32)}\n',
                encoding='utf-8',
            )
            demo_dir = root / '.nerve-demo'
            demo_dir.mkdir(mode=0o700)
            (demo_dir / 'agent.key').write_text(agent_key + '\n', encoding='utf-8')

            old_inbox = 'aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa'
            new_inbox = 'bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb'
            base_cfg = (root / 'configs' / 'dev' / 'cortex.yaml').read_text(encoding='utf-8')
            (demo_dir / 'demo-cortex.yaml').write_text(
                demo.render_demo_cortex_config(base_cfg, old_inbox, agent_key), encoding='utf-8'
            )
            (demo_dir / 'docker-compose.demo.yml').write_text(
                demo.render_compose_override(demo_image='', include_config=True), encoding='utf-8'
            )

            state = FakeCortexState(root, inbox_id=new_inbox)
            server = start_fake_cortex(state)
            self.addCleanup(server.shutdown)
            self.addCleanup(server.server_close)

            commands = []
            with patch.object(demo.subprocess, 'run', side_effect=self._make_docker_mock(state, commands)):
                demo.run_demo(
                    root=root,
                    environ={'PATH': '', 'NERVE_HTTP_PORT': str(server.server_port)},
                    thread_timeout=5,
                    seed_timeout=5,
                    poll_interval=0.01,
                    stdout=io.StringIO(),
                )

            # Should have regenerated demo-cortex.yaml for new_inbox and force-recreated cortex.
            cfg_text = (demo_dir / 'demo-cortex.yaml').read_text(encoding='utf-8')
            self.assertIn(new_inbox, cfg_text)
            self.assertNotIn(old_inbox, cfg_text)
            self.assertTrue(any('--force-recreate' in cmd and 'cortex' in cmd for cmd in commands))

    def test_bind_data_mode_creates_host_dirs_and_mounts_override(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_workspace(tmp)
            state = FakeCortexState(root)
            server = start_fake_cortex(state)
            self.addCleanup(server.shutdown)
            self.addCleanup(server.server_close)

            commands = []
            with patch.object(demo.subprocess, 'run', side_effect=self._make_docker_mock(state, commands)):
                demo.run_demo(
                    root=root,
                    environ={
                        'PATH': '',
                        'NERVE_HTTP_PORT': str(server.server_port),
                        'NERVE_DEMO_BIND_DATA': '1',
                    },
                    thread_timeout=5,
                    seed_timeout=5,
                    poll_interval=0.01,
                    stdout=io.StringIO(),
                )

            override_text = (root / '.nerve-demo' / 'docker-compose.demo.yml').read_text(encoding='utf-8')
            for service, target in demo.BIND_DATA_TARGETS:
                self.assertTrue((root / '.nerve-demo' / 'data' / service).is_dir())
                self.assertIn(f'./.nerve-demo/data/{service}:{target}', override_text)
            # Initial compose up must already include the override so Postgres/Redis use bind mounts.
            self.assertIn('.nerve-demo/docker-compose.demo.yml', commands[0])


if __name__ == '__main__':
    unittest.main()
