#!/usr/bin/env python3
"""One-command local Nerve demo with a separate mailbox-scoped agent key.

Starts the local Compose full profile (PostgreSQL, Redis, Mailpit, Stalwart,
and Cortex), configures a dedicated mailbox-scoped agent key in
.nerve-demo/agent.key, seeds synthetic support threads idempotently, verifies
MCP access and /debug privilege separation, and prints a secret-free summary.

Uses only Python's standard library.
"""
import argparse
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

ROOT = Path(__file__).resolve().parents[2]
REQUIRED_ENV_KEYS = ('NERVE_API_KEY', 'POSTGRES_PASSWORD', 'STALWART_PASSWORD')
MCP_PROTOCOL_VERSION = '2025-11-25'
DEMO_DIR_NAME = '.nerve-demo'
AGENT_KEY_NAME = 'agent.key'
DEMO_CONFIG_NAME = 'demo-cortex.yaml'
DEMO_COMPOSE_NAME = 'docker-compose.demo.yml'
CONTAINER_CONFIG_PATH = '/run/nerve/demo-cortex.yaml'
BIND_DATA_TARGETS = (
    ('postgres', '/var/lib/postgresql/data'),
    ('redis', '/data'),
    ('mailpit', '/data'),
    ('stalwart', '/opt/stalwart/data'),
)


class _NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise urllib.error.HTTPError(req.full_url, code, 'Redirect refused', headers, fp)


def _http_opener():
    # Bypass host proxy env vars and refuse redirects so bearer tokens stay on loopback.
    return urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirectHandler())


def redact_secrets(text, secret_values):
    redacted = text
    for value in secret_values:
        if value:
            redacted = redacted.replace(value, '[redacted]')
    return redacted


def _has_forbidden_chars(value):
    return any(ch.isspace() or ord(ch) < 32 or ord(ch) == 127 for ch in value)


def _validate_port(raw_value, name):
    text = str(raw_value).strip()
    if not text.isdigit():
        raise RuntimeError(f'{name} must be a TCP port number')
    port = int(text)
    if port < 1 or port > 65535:
        raise RuntimeError(f'{name} must be between 1 and 65535')
    return port


def _create_private_file_exclusive(path, content, mode=0o600):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode)
    handle = None
    try:
        os.fchmod(fd, mode)
        handle = os.fdopen(fd, 'w', encoding='utf-8')
        handle.write(content)
        handle.flush()
        os.fsync(handle.fileno())
    except BaseException:
        if handle is not None:
            handle.close()
        else:
            os.close(fd)
        raise
    else:
        handle.close()


def _write_private_file(path, content, mode=0o600):
    fd, tmp_name = tempfile.mkstemp(prefix=f'.{path.name}.', dir=str(path.parent))
    tmp_path = Path(tmp_name)
    handle = None
    try:
        os.fchmod(fd, mode)
        handle = os.fdopen(fd, 'w', encoding='utf-8')
        handle.write(content)
        handle.flush()
        os.fsync(handle.fileno())
        handle.close()
        handle = None
        os.replace(tmp_path, path)
        os.chmod(path, mode)
    except BaseException:
        if handle is not None:
            handle.close()
        try:
            tmp_path.unlink()
        except OSError:
            pass
        raise


def parse_env_file(text):
    values = {}
    for raw_line in text.splitlines():
        line = raw_line.strip()
        if not line or line.startswith('#'):
            continue
        if line.startswith('export '):
            line = line[len('export '):].lstrip()
        if '=' not in line:
            continue
        key, value = line.split('=', 1)
        key = key.strip()
        if not key:
            continue
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ('"', "'"):
            value = value[1:-1]
        values[key] = value
    return values


def ensure_env(root):
    env_path = root / '.env'
    generated = {key: secrets.token_hex(32) for key in REQUIRED_ENV_KEYS}
    content = ''.join(f'{key}={generated[key]}\n' for key in REQUIRED_ENV_KEYS)
    try:
        _create_private_file_exclusive(env_path, content, mode=0o600)
        return dict(generated)
    except FileExistsError:
        pass

    values = parse_env_file(env_path.read_text(encoding='utf-8'))
    missing = [key for key in REQUIRED_ENV_KEYS if not values.get(key, '').strip()]
    if missing:
        raise RuntimeError(
            f'Existing .env is missing required non-empty keys: {", ".join(missing)}'
        )
    owner_key = values['NERVE_API_KEY']
    if _has_forbidden_chars(owner_key):
        raise RuntimeError('Existing .env has invalid whitespace or control characters in NERVE_API_KEY')
    return values


def ensure_agent_key(root, owner_key):
    demo_dir = root / DEMO_DIR_NAME
    demo_dir.mkdir(mode=0o700, exist_ok=True)
    os.chmod(demo_dir, 0o700)

    agent_key_path = demo_dir / AGENT_KEY_NAME
    candidate = secrets.token_hex(32)
    while secrets.compare_digest(candidate, owner_key):
        candidate = secrets.token_hex(32)

    try:
        _create_private_file_exclusive(agent_key_path, candidate + '\n', mode=0o600)
        agent_key = candidate
    except FileExistsError:
        agent_key = agent_key_path.read_text(encoding='utf-8').strip()

    if not agent_key or _has_forbidden_chars(agent_key):
        raise RuntimeError(f'{DEMO_DIR_NAME}/{AGENT_KEY_NAME} must contain a single non-empty token')
    if secrets.compare_digest(agent_key, owner_key):
        raise RuntimeError(f'{DEMO_DIR_NAME}/{AGENT_KEY_NAME} must be distinct from NERVE_API_KEY')
    return agent_key


def _unquote_yaml_scalar(raw):
    text = raw.strip()
    if len(text) >= 2 and text[0] == '"' and text[-1] == '"':
        try:
            decoded = json.loads(text)
            if isinstance(decoded, str):
                return decoded
        except json.JSONDecodeError:
            return text[1:-1]
    if len(text) >= 2 and text[0] == "'" and text[-1] == "'":
        return text[1:-1].replace("''", "'")
    return text


def render_demo_cortex_config(base_text, inbox_id, agent_key):
    if not inbox_id or _has_forbidden_chars(inbox_id):
        raise RuntimeError('Discovered inbox ID is invalid')
    if not agent_key or _has_forbidden_chars(agent_key):
        raise RuntimeError('Agent key is invalid')

    lines = base_text.splitlines()
    out = []
    section = None
    jmap_seen = False
    jmap_poll_updated = False
    security_seen = False
    local_keys_inserted = False
    smtp_host = None
    smtp_port = None
    allow_outbound = None

    local_keys_block = [
        '  local_api_keys:',
        f'    - token: {json.dumps(agent_key)}',
        '      inbox_ids:',
        f'        - {json.dumps(inbox_id)}',
    ]

    def flush_section_tail(ending_section):
        nonlocal jmap_poll_updated, local_keys_inserted
        if ending_section == 'jmap' and not jmap_poll_updated:
            insert_at = len(out)
            while insert_at > 0 and not out[insert_at - 1].strip():
                insert_at -= 1
            out[insert_at:insert_at] = ['  poll_interval: 5s']
            jmap_poll_updated = True
        if ending_section == 'security' and not local_keys_inserted:
            insert_at = len(out)
            while insert_at > 0 and not out[insert_at - 1].strip():
                insert_at -= 1
            out[insert_at:insert_at] = local_keys_block
            local_keys_inserted = True

    top_level_re = re.compile(r'^([a-zA-Z0-9_]+):\s*(?:#.*)?$')
    poll_re = re.compile(r'^(\s+)poll_interval\s*:')

    for line in lines:
        top_match = top_level_re.match(line)
        if top_match:
            flush_section_tail(section)
            section = top_match.group(1)
            if section == 'jmap':
                jmap_seen = True
            elif section == 'security':
                security_seen = True
            out.append(line)
            continue

        stripped = line.strip()
        if section == 'jmap':
            poll_match = poll_re.match(line)
            if poll_match:
                out.append(f'{poll_match.group(1)}poll_interval: 5s')
                jmap_poll_updated = True
                continue
        elif section == 'smtp':
            if stripped.startswith('host:'):
                smtp_host = _unquote_yaml_scalar(stripped.split(':', 1)[1])
            elif stripped.startswith('port:'):
                smtp_port = _unquote_yaml_scalar(stripped.split(':', 1)[1])
        elif section == 'security':
            if stripped.startswith('local_api_keys:'):
                raise RuntimeError('Base configs/dev/cortex.yaml unexpectedly defines security.local_api_keys')
            if stripped.startswith('allow_outbound:'):
                allow_outbound = _unquote_yaml_scalar(stripped.split(':', 1)[1]).lower()

        out.append(line)

    flush_section_tail(section)

    if not jmap_seen or not jmap_poll_updated:
        raise RuntimeError('Base configs/dev/cortex.yaml is missing jmap section')
    if not security_seen or not local_keys_inserted:
        raise RuntimeError('Base configs/dev/cortex.yaml is missing security section')
    if smtp_host != 'mailpit' or smtp_port != '1025':
        raise RuntimeError('Demo config must keep SMTP pointed strictly to mailpit:1025')
    if allow_outbound != 'false':
        raise RuntimeError('Demo config must keep security.allow_outbound set to false')

    return '\n'.join(out) + '\n'


def demo_config_matches(text, inbox_id, agent_key):
    section = None
    in_local_keys = False
    in_inbox_ids = False
    entries = []
    current = None
    top_level_re = re.compile(r'^([a-zA-Z0-9_]+):\s*(?:#.*)?$')

    for line in text.splitlines():
        top_match = top_level_re.match(line)
        if top_match:
            if current is not None:
                entries.append(current)
                current = None
            section = top_match.group(1)
            in_local_keys = False
            in_inbox_ids = False
            continue
        if section != 'security':
            continue
        stripped = line.strip()
        if not stripped or stripped.startswith('#'):
            continue
        indent = len(line) - len(line.lstrip(' '))
        if indent == 2:
            if current is not None:
                entries.append(current)
                current = None
            in_inbox_ids = False
            in_local_keys = stripped == 'local_api_keys:'
            continue
        if not in_local_keys:
            continue
        if stripped.startswith('- token:'):
            if current is not None:
                entries.append(current)
            token_val = _unquote_yaml_scalar(stripped[len('- token:'):])
            current = {'token': token_val, 'inbox_ids': []}
            in_inbox_ids = False
        elif current is not None and stripped == 'inbox_ids:':
            in_inbox_ids = True
        elif current is not None and in_inbox_ids and stripped.startswith('- '):
            current['inbox_ids'].append(_unquote_yaml_scalar(stripped[2:]))
        elif current is not None and stripped.startswith('token:'):
            current['token'] = _unquote_yaml_scalar(stripped[len('token:'):])
            in_inbox_ids = False

    if current is not None:
        entries.append(current)

    for entry in entries:
        if secrets.compare_digest(entry['token'], agent_key) and entry['inbox_ids'] == [inbox_id]:
            return True
    return False


def _parse_bool_flag(value):
    return str(value or '').strip().lower() in ('1', 'true', 'yes', 'on')


def _ensure_bind_data_dirs(demo_dir):
    data_root = demo_dir / 'data'
    data_root.mkdir(mode=0o755, exist_ok=True)
    os.chmod(data_root, 0o755)
    mounts = {}
    for service, target in BIND_DATA_TARGETS:
        service_dir = data_root / service
        service_dir.mkdir(mode=0o777, exist_ok=True)
        os.chmod(service_dir, 0o777)
        mounts[service] = (f'./{DEMO_DIR_NAME}/data/{service}', target)
    return mounts


def render_compose_override(demo_image='', include_config=True, bind_data=False):
    lines = ['services:', '  cortex:']
    if demo_image:
        lines.append(f'    image: {json.dumps(demo_image)}')
    if include_config:
        lines.extend([
            '    environment:',
            f'      NERVE_CONFIG: {CONTAINER_CONFIG_PATH}',
            '    volumes:',
            f'      - ./{DEMO_DIR_NAME}/{DEMO_CONFIG_NAME}:{CONTAINER_CONFIG_PATH}:ro',
        ])
    if bind_data:
        for service, target in BIND_DATA_TARGETS:
            lines.extend([
                f'  {service}:',
                '    volumes:',
                f'      - ./{DEMO_DIR_NAME}/data/{service}:{target}',
            ])
    return '\n'.join(lines) + '\n'


def run_command(command, env, secret_values=(), cwd=None, timeout=900):
    # Process exceptions include argv/output; never chain them into tracebacks.
    try:
        result = subprocess.run(
            command,
            env=env,
            cwd=cwd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=timeout,
        )
    except subprocess.TimeoutExpired:
        raise RuntimeError(f'Command timed out after {timeout} seconds') from None
    except (OSError, subprocess.SubprocessError):
        raise RuntimeError('Command could not complete') from None
    if result.returncode:
        detail = result.stderr.decode(errors='replace')
        # Redact before truncating, so the boundary cannot expose part of a key.
        detail = redact_secrets(detail, secret_values)
        raise RuntimeError(f'Command failed ({result.returncode}): {detail[-4000:]}')
    return result.stdout.decode(errors='replace')


class MCPClient:
    def __init__(self, port, token, secret_values=(), client_name='nerve-demo', timeout=15):
        self.url = f'http://127.0.0.1:{port}/mcp'
        self.token = token
        self.secret_values = secret_values
        self.timeout = timeout
        self.session = ''
        self.seq = 0
        self._opener = _http_opener()
        self.call(
            'initialize',
            {
                'protocolVersion': MCP_PROTOCOL_VERSION,
                'capabilities': {},
                'clientInfo': {'name': client_name, 'version': '1'},
            },
        )

    def call(self, method, params):
        self.seq += 1
        headers = {
            'Content-Type': 'application/json',
            'Accept': 'application/json',
            'MCP-Protocol-Version': MCP_PROTOCOL_VERSION,
            'Authorization': 'Bearer ' + self.token,
        }
        if self.session:
            headers['MCP-Session-Id'] = self.session
        body = json.dumps(
            {'jsonrpc': '2.0', 'id': self.seq, 'method': method, 'params': params}
        ).encode('utf-8')
        req = urllib.request.Request(self.url, body, headers=headers)
        try:
            with self._opener.open(req, timeout=self.timeout) as response:
                self.session = response.headers.get('MCP-Session-Id', self.session)
                data = json.load(response)
        except urllib.error.HTTPError as err:
            code = err.code
            err.close()
            raise RuntimeError(f'MCP {method} failed with HTTP {code}') from None
        except (urllib.error.URLError, OSError, json.JSONDecodeError) as err:
            detail = redact_secrets(str(err), self.secret_values)
            raise RuntimeError(f'MCP {method} request failed: {detail}') from None

        if data.get('id') != self.seq:
            raise RuntimeError(f'MCP {method} response id mismatch')
        if 'error' in data and data['error'] is not None:
            detail = redact_secrets(str(data['error']), self.secret_values)
            raise RuntimeError(f'MCP {method} returned error: {detail}')
        result = data.get('result')
        if not isinstance(result, dict):
            raise RuntimeError(f'MCP {method} returned invalid result')
        if result.get('isError'):
            raise RuntimeError(f'MCP {method} returned tool error')
        return result

    def inbox_ids(self):
        result = self.call('resources/read', {'uri': 'email://inboxes'})
        ids = result.get('inbox_ids') or []
        return [str(item).strip() for item in ids if str(item).strip()]

    def list_threads(self, inbox_id, limit=100):
        result = self.call(
            'tools/call',
            {'name': 'list_threads', 'arguments': {'inbox_id': inbox_id, 'limit': limit}},
        )
        return result.get('threads') or []


def verify_debug_forbidden_for_agent(port, agent_key, timeout=10):
    req = urllib.request.Request(
        f'http://127.0.0.1:{port}/debug',
        headers={'Authorization': 'Bearer ' + agent_key},
        method='GET',
    )
    opener = _http_opener()
    try:
        with opener.open(req, timeout=timeout) as response:
            status = response.status
    except urllib.error.HTTPError as err:
        status = err.code
        err.close()
    except (urllib.error.URLError, OSError) as err:
        raise RuntimeError(f'Privilege-separation check failed: GET /debug unreachable ({err.reason if hasattr(err, "reason") else type(err).__name__})') from None

    if status != 403:
        raise RuntimeError(
            f'Privilege-separation check failed: GET /debug with agent key returned HTTP {status}, expected 403'
        )


def _wait_for_seed(compose_fn, timeout=60, poll_interval=1.0):
    deadline = time.monotonic() + timeout
    last_error = None
    while True:
        try:
            compose_fn(
                'exec',
                '-T',
                '-e',
                'NERVE_SMTP_HOST=stalwart',
                '-e',
                'NERVE_SMTP_PORT=25',
                'cortex',
                '/app/neuralmail',
                'seed',
            )
            return
        except RuntimeError as err:
            last_error = err
            if time.monotonic() >= deadline:
                raise last_error
            time.sleep(poll_interval)


def _wait_for_threads(agent_client, inbox_id, timeout=60, poll_interval=1.0):
    deadline = time.monotonic() + timeout
    while True:
        threads = agent_client.list_threads(inbox_id)
        if len(threads) >= 1:
            return threads
        if time.monotonic() >= deadline:
            raise RuntimeError(
                f'Timed out after {timeout}s waiting for seeded threads in inbox {inbox_id}'
            )
        time.sleep(poll_interval)


def _extract_subject(thread):
    if isinstance(thread, dict):
        subject = thread.get('Subject') or thread.get('subject') or ''
        if subject:
            return str(subject)
    return '(no subject)'


def format_summary(elapsed_seconds, inbox_id, threads, http_port, viewer_port):
    first_subject = _extract_subject(threads[0])
    mcp_url = f'http://127.0.0.1:{http_port}/mcp'
    viewer_url = f'http://127.0.0.1:{viewer_port}'
    key_rel = f'{DEMO_DIR_NAME}/{AGENT_KEY_NAME}'
    lines = [
        f'Nerve demo ready in {elapsed_seconds:.1f}s',
        f'Inbox UUID: {inbox_id}',
        f'Threads: {len(threads)} (first subject: {first_subject})',
        f'MCP endpoint: {mcp_url}',
        f'Mailpit viewer: {viewer_url}',
        f'Mailbox-scoped agent key: {key_rel} (owner key stays in .env; /debug returns 403 for agent key)',
        'Outbound delivery: captured locally in Mailpit only (allow_outbound=false; no Internet SMTP)',
        '',
        'Try MCP with the mailbox-scoped agent key:',
        f'  SESSION=$(curl -sS -D - -o /dev/null {mcp_url} \\',
        f'    -H "Authorization: Bearer $(cat {key_rel})" \\',
        '    -H "Content-Type: application/json" \\',
        f'    -H "MCP-Protocol-Version: {MCP_PROTOCOL_VERSION}" \\',
        f'    -d \'{{"jsonrpc":"2.0","id":1,"method":"initialize","params":{{"protocolVersion":"{MCP_PROTOCOL_VERSION}","capabilities":{{}},"clientInfo":{{"name":"curl","version":"1"}}}}}}\' \\',
        '    | awk -F\': \' \'tolower($1)=="mcp-session-id"{gsub(/\\r/,"",$2); print $2}\')',
        f'  curl -sS {mcp_url} \\',
        f'    -H "Authorization: Bearer $(cat {key_rel})" \\',
        '    -H "Content-Type: application/json" \\',
        f'    -H "MCP-Protocol-Version: {MCP_PROTOCOL_VERSION}" \\',
        '    -H "MCP-Session-Id: $SESSION" \\',
        f'    -d \'{{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{{"name":"list_threads","arguments":{{"inbox_id":"{inbox_id}","limit":10}}}}}}\'',
    ]
    return '\n'.join(lines)


def run_demo(
    root=ROOT,
    environ=None,
    thread_timeout=60,
    seed_timeout=60,
    poll_interval=1.0,
    stdout=None,
    bind_data=None,
):
    started_at = time.monotonic()
    root = Path(root)
    env_in = dict(os.environ if environ is None else environ)
    out_stream = sys.stdout if stdout is None else stdout

    demo_image = env_in.get('NERVE_DEMO_IMAGE', '').strip()
    if demo_image and _has_forbidden_chars(demo_image):
        raise RuntimeError('NERVE_DEMO_IMAGE must not contain whitespace or control characters')
    if bind_data is None:
        bind_data = _parse_bool_flag(env_in.get('NERVE_DEMO_BIND_DATA', ''))

    env_values = ensure_env(root)
    owner_key = env_values['NERVE_API_KEY']
    postgres_password = env_values['POSTGRES_PASSWORD']
    stalwart_password = env_values['STALWART_PASSWORD']

    http_port = _validate_port(
        env_in.get('NERVE_HTTP_PORT') or env_values.get('NERVE_HTTP_PORT') or '8088',
        'NERVE_HTTP_PORT',
    )
    viewer_port = _validate_port(
        env_in.get('NERVE_VIEWER_PORT') or env_values.get('NERVE_VIEWER_PORT') or '8025',
        'NERVE_VIEWER_PORT',
    )

    agent_key = ensure_agent_key(root, owner_key)
    secret_values = tuple(
        dict.fromkeys(
            v
            for v in (
                owner_key,
                postgres_password,
                stalwart_password,
                agent_key,
                *(env_in.get(k, '') for k in REQUIRED_ENV_KEYS),
            )
            if v
        )
    )

    demo_dir = root / DEMO_DIR_NAME
    if bind_data:
        _ensure_bind_data_dirs(demo_dir)
    demo_config_path = demo_dir / DEMO_CONFIG_NAME
    override_compose_path = demo_dir / DEMO_COMPOSE_NAME
    override_rel = f'{DEMO_DIR_NAME}/{DEMO_COMPOSE_NAME}'

    def compose(compose_files, *args):
        cmd = ['docker', 'compose']
        for item in compose_files:
            cmd.extend(['-f', item])
        cmd.extend(args)
        return run_command(cmd, env_in, secret_values=secret_values, cwd=str(root))

    override_files = ['docker-compose.yml', override_rel]
    initial_used_full_override = False
    if override_compose_path.exists() and demo_config_path.exists():
        expected_override = render_compose_override(
            demo_image=demo_image, include_config=True, bind_data=bind_data
        )
        if override_compose_path.read_text(encoding='utf-8') != expected_override:
            _write_private_file(override_compose_path, expected_override, mode=0o600)
        elif stat.S_IMODE(override_compose_path.stat().st_mode) != 0o600:
            os.chmod(override_compose_path, 0o600)
        initial_files = override_files
        initial_used_full_override = True
    elif demo_image or bind_data:
        _write_private_file(
            override_compose_path,
            render_compose_override(demo_image=demo_image, include_config=False, bind_data=bind_data),
            mode=0o600,
        )
        initial_files = override_files
    else:
        initial_files = ['docker-compose.yml']

    initial_up = ['--profile', 'full', 'up', '-d']
    if demo_image:
        initial_up.append('--no-build')
    else:
        initial_up.append('--build')
    initial_up.append('--wait')
    compose(initial_files, *initial_up)

    # Discover default inbox UUID using the owner key during setup only.
    owner_client = MCPClient(http_port, owner_key, secret_values=secret_values, client_name='nerve-demo-setup')
    inboxes = owner_client.inbox_ids()
    if not inboxes:
        raise RuntimeError('No inbox returned by email://inboxes')
    inbox_id = inboxes[0]

    # demo-cortex.yaml lives inside the 0700 .nerve-demo/ directory (blocking other
    # host users) and is bind-mounted read-only into cortex, which runs as non-root
    # Alpine USER neuralmail. Mode 0644 lets native Linux Docker Engine read the mount.
    demo_cfg_mode = 0o644
    base_config_text = (root / 'configs' / 'dev' / 'cortex.yaml').read_text(encoding='utf-8')
    config_changed = False
    if demo_config_path.exists() and demo_config_matches(
        demo_config_path.read_text(encoding='utf-8'), inbox_id, agent_key
    ):
        if stat.S_IMODE(demo_config_path.stat().st_mode) != demo_cfg_mode:
            os.chmod(demo_config_path, demo_cfg_mode)
    else:
        rendered_config = render_demo_cortex_config(base_config_text, inbox_id, agent_key)
        _write_private_file(demo_config_path, rendered_config, mode=demo_cfg_mode)
        config_changed = True

    expected_override = render_compose_override(
        demo_image=demo_image, include_config=True, bind_data=bind_data
    )
    compose_changed = False
    if override_compose_path.exists() and override_compose_path.read_text(encoding='utf-8') == expected_override:
        if stat.S_IMODE(override_compose_path.stat().st_mode) != 0o600:
            os.chmod(override_compose_path, 0o600)
    else:
        _write_private_file(override_compose_path, expected_override, mode=0o600)
        compose_changed = True

    if not initial_used_full_override or config_changed or compose_changed:
        apply_up = ['--profile', 'full', 'up', '-d']
        if demo_image:
            apply_up.append('--no-build')
        if initial_used_full_override and config_changed and not compose_changed:
            apply_up.append('--force-recreate')
        apply_up.extend(['--wait', 'cortex'])
        compose(override_files, *apply_up)

    # From here onward, verify everything using ONLY the mailbox-scoped agent key.
    agent_client = MCPClient(http_port, agent_key, secret_values=secret_values, client_name='nerve-demo')
    threads = agent_client.list_threads(inbox_id)
    if len(threads) == 0:
        _wait_for_seed(
            lambda *args: compose(override_files, *args),
            timeout=seed_timeout,
            poll_interval=poll_interval,
        )
        threads = _wait_for_threads(
            agent_client,
            inbox_id,
            timeout=thread_timeout,
            poll_interval=poll_interval,
        )

    verify_debug_forbidden_for_agent(http_port, agent_key)

    elapsed = time.monotonic() - started_at
    summary = format_summary(elapsed, inbox_id, threads, http_port, viewer_port)
    for secret in secret_values:
        if secret and secret in summary:
            raise RuntimeError('Refusing to emit summary containing secret material')
    print(summary, file=out_stream, flush=True)
    return {
        'elapsed': elapsed,
        'inbox_id': inbox_id,
        'thread_count': len(threads),
        'first_subject': _extract_subject(threads[0]),
        'http_port': http_port,
        'viewer_port': viewer_port,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        '--bind-data',
        action='store_true',
        default=None,
        help='Store Postgres/Redis/Mailpit/Stalwart data under .nerve-demo/data instead of Docker volumes.',
    )
    args = parser.parse_args()
    try:
        run_demo(ROOT, os.environ, bind_data=True if args.bind_data else None)
    except RuntimeError as err:
        print(f'ERROR: {err}', file=sys.stderr)
        sys.exit(1)


if __name__ == '__main__':
    main()
