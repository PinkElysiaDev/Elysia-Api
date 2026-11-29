from copy import deepcopy
import hashlib
import json
import re
from uuid import uuid4


CHAT = 'openai-chat-completions'
ANTHROPIC = 'anthropic-messages'
PRESETS = {CHAT, ANTHROPIC, 'openai-responses', 'google-generate-content'}
STOCK_CASES = (
    ('chat-short', CHAT, 'short', False, 1, 1536),
    ('history256k', CHAT, 'history256k', False, 1, 96),
    ('stream256-cross', ANTHROPIC, 'short', True, 1, 32),
    ('image2', ANTHROPIC, 'short', False, 1, 40),
    ('chat-anthropic', ANTHROPIC, 'short', False, 1, 1536),
    ('tools32', CHAT, 'tools32', False, 1, 384),
    ('burst4', CHAT, 'short', False, 4, 3072),
    ('stream256', CHAT, 'short', True, 1, 32),
)
IMAGE = {'SHA256': '5b766f6d76a999636fd93b4e039d5a32187f84a19c0950449f0c721da0223914', 'Bytes': 2 << 20}
IMAGE_REQUEST = {'SHA256': 'e4d7a6bf36f4b0aaa184a63e59831e4be7020c4ebe6189ffec9517bcfd3e125b', 'Bytes': 2_097_460}
IMAGE_RESPONSE = b'{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"complete"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}'
ROUTE = {CHAT: '/v1/chat/completions', ANTHROPIC: '/v1/messages'}


def stock_cases(perf, arms, provider):
    require = perf.require
    require(len(STOCK_CASES) == 8 and len({item[0] for item in STOCK_CASES}) == 8
            and tuple(perf.BATCH.items()) == tuple((case, count) for case, _, _, _, _, count in STOCK_CASES)
            and tuple(arms) == ('dev173', 'candidate') and arms['dev173']['commit'] == perf.PINNED['dev173']
            and provider['commit'] == perf.PINNED['provider'] and arms['candidate']['commit'] not in perf.PINNED.values(),
            'stock diagnostics require exactly the eight distinct stock cases and the two actual arms')
    for case, target, request, stream, workers, _ in STOCK_CASES:
        image = case == 'image2'
        wanted = {'ELYSIA_FLAME_WORKLOAD': 'image' if image else 'small', 'ELYSIA_FLAME_MODE': 'measure',
                  'ELYSIA_FLAME_SOURCE': '' if image else CHAT, 'ELYSIA_FLAME_TARGET': '' if image else target,
                  'ELYSIA_FLAME_REQUEST': request, 'ELYSIA_FLAME_STREAM': 'sse' if stream else 'json',
                  'ELYSIA_FLAME_FRAMES': '256' if stream else '16', 'ELYSIA_FLAME_FRAME_BYTES': '256',
                  'ELYSIA_FLAME_REQUESTS': '4' if image else '32', 'ELYSIA_FLAME_REPEATS': '1', 'ELYSIA_FLAME_WARMUP': '4',
                  'ELYSIA_FLAME_SECONDS': '12', 'ELYSIA_FLAME_COLD': '1', 'ELYSIA_FLAME_TIMELINE': '1',
                  'ELYSIA_FLAME_RELOAD': '', 'ELYSIA_FLAME_RECOVERY_MS': '1000', 'ELYSIA_FLAME_VERIFY_EXACT': '1',
                  'ELYSIA_CONVERSION_HTTP_MIB': '2', 'ELYSIA_CONVERSION_HTTP_WORKERS': str(workers),
                  'ELYSIA_CONVERSION_HTTP_CANDIDATES': '1', 'ELYSIA_CONVERSION_HTTP_LOG': 'off'}
        require(all(arm['report']['fixtureSettings'][case] == wanted for arm in (*arms.values(), provider)),
                f'{case}: prepared settings are not the inherited stock fixture')


def hex_digest(value):
    return isinstance(value, str) and re.fullmatch(r'[0-9a-f]{64}', value) is not None


def payload_digest(value):
    return isinstance(value, dict) and set(value) == {'SHA256', 'Bytes'} and hex_digest(value['SHA256']) and type(value['Bytes']) is int and value['Bytes'] > 0


def provider_proof_matches(case, target, proof, fixed):
    return proof == (fixed | {'Packages': {} if case == 'image2' else {target: fixed['Packages'][target]}})


def image_request_matches(client, upstream):
    return client.get('Body') == IMAGE_REQUEST and client.get('Image') == upstream.get('Image') == IMAGE


def gateway_proof_matches(proof, commit, compiler, source, target):
    if set(proof) != {'Execution', 'Commit', 'Compiler', 'Packages', 'Policies'} or \
            (proof['Execution'], proof['Commit'], proof['Compiler']) != ('production', commit, compiler):
        return False
    packages, policies = proof['Packages'], proof['Policies']
    if not isinstance(packages, dict) or set(packages) != PRESETS or not all(map(hex_digest, packages.values())) or not isinstance(policies, dict):
        return False
    route = (packages[source], packages[target])
    parts = [identity.split(':') for identity in policies]
    return (all(len(row) == 3 and all(hex_digest(revision) for revision in row[:2]) and (not row[2] or hex_digest(row[2]))
                for row in parts) and all(map(hex_digest, policies.values())) and any(tuple(row[:2]) == route for row in parts))


def match_stock_wire(expected, actual):
    return all(expected[role] == actual[role] for role in ('client', 'gateway', 'provider'))


def exact_witness_keys(rows, ids):
    return isinstance(rows, dict) and set(rows) == set(ids)


def complete_provider_return(actual, written, uri, stream):
    entity = actual['Entity']
    frames = entity['Frames'] or []
    return (actual['Method'] == 'POST' and actual['URI'] == uri
            and actual['Status'] == written['Status'] and actual['StatusLine'] == '200 OK' and actual['Protocol'] == 'HTTP/1.1'
            and actual['Headers']['Content-Type'] == written['Headers']['Content-Type'] and 'Content-Encoding' not in actual['Headers']
            and not actual['Uncompressed'] and actual['EOF'] and actual['Closed'] and not actual['ReadFailed'] and not actual['CloseFailed']
            and written['Complete'] and entity == written['Entity'] and (actual['Trailers'] or {}) == (written['Trailers'] or {})
            and entity['PendingFrameBytes'] == 0 and payload_digest(entity['Body'])
            and (bool(frames) is stream) and all(map(payload_digest, frames))
            and (not stream or sum(frame['Bytes'] for frame in frames) == entity['Body']['Bytes']))


def unique_wire_json(raw, label):
    def pairs(entries):
        result = {}
        for key, value in entries:
            if key in result:
                raise RuntimeError(f'{label}: duplicate wire key {key}')
            result[key] = value
        return result
    return json.loads(raw, object_pairs_hook=pairs)


def stock_wire_controls(require, fixed):
    def digest(raw):
        return {'SHA256': hashlib.sha256(raw).hexdigest(), 'Bytes': len(raw)}

    original, reordered = b'{"a":1,"b":2}', b'{"b":2,"a":1}'
    require(len(original) == len(reordered) and json.loads(original) == json.loads(reordered), 'invalid lexical discriminator')
    exchange = {'Request': {'Body': digest(original)}, 'Response': {'Body': digest(original), 'Trailers': {'X-Elysia-Stream-Error': None}}}
    reference = {'client': {'steady/0001': exchange}, 'provider': {'steady/0001': deepcopy(exchange)}, 'gateway': {'steady/0001': {'Target': CHAT}}}
    require(match_stock_wire(reference, deepcopy(reference)), 'exact wire control did not match')
    for role, leg in (('client', 'Response'), ('provider', 'Request')):
        variant = deepcopy(reference)
        variant[role]['steady/0001'][leg]['Body'] = digest(reordered)
        require(not match_stock_wire(reference, variant), f'{role}: equal length and semantics concealed different wire bytes')
    variant = deepcopy(reference)
    variant['client']['steady/0001']['Response']['Body'] = digest(original[:-1])
    require(not match_stock_wire(reference, variant), 'partial write accepted as the complete exact wire')
    variant = deepcopy(reference)
    variant['client']['steady/0001']['Response']['Trailers']['X-Elysia-Stream-Error'] = ['protocol_stream_error']
    require(not match_stock_wire(reference, variant), 'trailer failure was normalized away')
    burst = deepcopy(reference)
    for role in burst:
        burst[role]['steady/0002'] = deepcopy(burst[role]['steady/0001'])
    burst['provider']['steady/0002']['Request']['Body'] = digest(reordered)
    interleaved = {role: dict(reversed(tuple(rows.items()))) for role, rows in burst.items()}
    require(match_stock_wire(burst, interleaved), 'parallel ordering changed keyed exchange equality')
    interleaved['provider']['steady/0001'], interleaved['provider']['steady/0002'] = interleaved['provider']['steady/0002'], interleaved['provider']['steady/0001']
    require(not match_stock_wire(burst, interleaved), 'parallel grouping erased independent route identity')
    require(exact_witness_keys(burst['client'], ('steady/0001', 'steady/0002'))
            and not exact_witness_keys(reference['client'], ('steady/0001', 'steady/0002')), 'missing keyed exchange admitted')
    try:
        unique_wire_json('{"steady/0001":{},"steady/0001":{}}', 'duplicate control')
    except RuntimeError as error:
        require('duplicate wire key steady/0001' in str(error), 'duplicate control failed for an unrelated reason')
    else:
        require(False, 'duplicate exchange admitted')
    frames = [digest(b'data: one\n\n'), digest(b'data: two\n\n')]
    entity = {'Body': digest(b'data: one\n\ndata: two\n\n'), 'Frames': frames, 'PendingFrameBytes': 0}
    written = {'Status': 200, 'Headers': {'Content-Type': ['text/event-stream']}, 'Complete': True,
               'Entity': entity, 'Trailers': {'X-Witness': ['end']}}
    received = written | {'Method': 'POST', 'URI': '/stream', 'StatusLine': '200 OK', 'Protocol': 'HTTP/1.1',
                         'Uncompressed': False, 'EOF': True, 'Closed': True, 'ReadFailed': False, 'CloseFailed': False}
    require(complete_provider_return(received, written, '/stream', True), 'complete provider receipt rejected')
    for change in ({'EOF': False}, {'Closed': False}, {'CloseFailed': True}, {'ReadFailed': True}, {'Trailers': {}},
                   {'Entity': entity | {'Frames': frames[::-1]}}, {'Entity': entity | {'Body': digest(b'data: one\n\n')}}):
        require(not complete_provider_return(received | change, written, '/stream', True), f'incomplete/reordered provider receipt accepted: {change}')
    require(not complete_provider_return(received, written | {'Complete': False}, '/stream', True), 'short provider write accepted')
    valid = fixed | {'Packages': {}}
    require(provider_proof_matches('image2', ANTHROPIC, valid, fixed)
            and not provider_proof_matches('chat-anthropic', ANTHROPIC, valid, fixed)
            and not provider_proof_matches('image2', ANTHROPIC, fixed, fixed)
            and not provider_proof_matches('image2', ANTHROPIC, valid | {'Compiler': ''}, fixed)
            and provider_proof_matches('chat-anthropic', ANTHROPIC, fixed | {'Packages': {ANTHROPIC: fixed['Packages'][ANTHROPIC]}}, fixed)
            and not provider_proof_matches('chat-anthropic', ANTHROPIC, fixed | {'Packages': {ANTHROPIC: '0' * 64}}, fixed)
            and image_request_matches({'Body': IMAGE_REQUEST, 'Image': IMAGE}, {'Image': IMAGE})
            and not image_request_matches({'Body': IMAGE_REQUEST, 'Image': IMAGE}, {'Image': IMAGE | {'SHA256': '0' * 64}}),
            'image proof control did not discriminate exact fixture, package map or payload identity')
    return ['identical', 'equal-length-semantic-reordering/response', 'equal-length-semantic-reordering/provider-request',
            'partial-write', 'trailer-failure', 'unordered-burst-dispatch/keyed-exchanges', 'unordered-burst-dispatch/misattributed-exchange',
            'missing-key', 'duplicate-key', 'provider-short-write', 'provider-ordered-frames', 'provider-trailer', 'provider-read-and-close',
            'image-provider-exact-empty-map', 'nonimage-empty-map-rejected', 'image-payload-mismatch', 'matrix-provider-revision-mismatch']


def instrumented_stock(perf, supplement, output, arms, provider, fixture_hashes, power):
    output.mkdir()
    require, sha, write, read = perf.require, perf.sha, perf.write, perf.read
    stock_cases(perf, arms, provider)
    builds = {}

    def verify(build, arm):
        folder, binary, overlay, manifest = build
        perf.checked_arm(arm)
        require(sha(binary) == manifest['binarySHA256'] and sha(overlay) == manifest['overlaySHA256']
                and sha(folder / 'tag-selection.json') == manifest['selectionSHA256']
                and sha(folder / 'test-list.log') == manifest['testListSHA256'], 'diagnostic build evidence changed')
        supplement.verify_overlay(arm['source'], overlay, manifest['inputs'])
        for file, digest in fixture_hashes.items():
            require(sha(arm['source'] / 'backend' / file) == digest, f'stock diagnostic fixture drift: {file}')

    def prepare_build(arm, folder, path, inputs, inventory, scope):
        source = arm['source'] / 'backend'
        supplement.verify_overlay(arm['source'], path, inputs)
        binary, selection = folder / 'gateway.test.exe', folder / 'tag-selection.json'
        integrity = ['node', perf.ROOT / 'scripts/verification/dsl3-overlay-integrity.mjs']
        perf.run([*integrity, 'seal', source, path, supplement.TAG, selection], source, folder, log='tag-selection')
        flag = '-X github.com/elysia-api/backend/server.AppCommit=' + arm['commit']
        perf.run(['go', 'test', '-c', '-buildvcs=true', '-pgo=off', '-overlay', path, '-tags', supplement.TAG,
                  f'-ldflags={flag}', '-o', binary, './server'], source, folder, log='build')
        perf.text(*integrity, 'verify', source, path, supplement.TAG, selection, cwd=source)
        perf.run([binary, '-test.list=^(TestConversionFlamegraph|TestConversionHTTPProcess|TestDSL3Stock.*|TestDSL3SupplementContinuousOwnership)$'],
                 source / 'server', folder, log='test-list')
        require(sorted((folder / 'test-list.log').read_text(encoding='utf-8').splitlines()) == sorted(inventory),
                f'{folder}: stock driver, process helper or controls not selected as intended')
        info = perf.text('go', 'version', '-m', binary)
        require(re.search(r':\s+go1\.27\.3\b', info) and flag in info and
                all(re.search(rf'^\s*build\s+{key}={value}\s*$', info, re.M)
                    for key, value in {'GOOS': 'windows', 'GOARCH': 'amd64', 'GOAMD64': 'v1', 'CGO_ENABLED': '0'}.items())
                and f'vcs.revision={arm["commit"]}' in info and 'vcs.modified=false' in info,
                f'{folder}: invalid stock instrumented build provenance')
        manifest = {'commit': arm['commit'], 'tree': arm['tree'], 'workingSHA256': arm['working'], 'binarySHA256': sha(binary),
                    'overlaySHA256': sha(path), 'selectionSHA256': sha(selection), 'inputs': inputs, 'buildInfo': info,
                    'testListSHA256': sha(folder / 'test-list.log'), 'scope': scope}
        require(manifest['binarySHA256'] != arm['report']['binarySHA256'], 'diagnostic binary is not separate from primary')
        build = (folder, binary, path, manifest)
        verify(build, arm)
        write(folder / 'manifest.json', manifest)
        return build

    helper, driver = 'server/conversion_http_performance_test.go', 'server/conversion_flamegraph_test.go'
    ordinary_inventory = ('TestConversionFlamegraph', 'TestConversionHTTPProcess')
    identity_test = 'TestDSL3StockFixtureIdentity'
    inventory = ordinary_inventory + ('TestDSL3StockCompiledRoots', 'TestDSL3SupplementContinuousOwnership')
    provider_folder = output / 'build' / 'fixed-provider-wire'
    provider_folder.mkdir(parents=True)
    path, inputs = supplement.stock_provider_overlay(provider['source'], provider_folder / 'overlay')
    provider_wire = prepare_build(provider, provider_folder, path, inputs, ordinary_inventory + (identity_test,), 'fixed provider fixture with same-run wire witness')
    for label, arm in arms.items():
        for lane in ('observe', 'stage-cpu'):
            folder = output / 'build' / label / lane
            folder.mkdir(parents=True)
            path, inputs = supplement.overlay(label, arm['source'], folder / 'overlay', physical=lane == 'observe', stock=True, transcript=True)
            destinations = {entry['path']: entry['overlaySHA256'] for entry in inputs}
            require(destinations.keys() & fixture_hashes.keys() == {helper, driver},
                    'stock attribution changed the original fixture outside the permitted witness sites')
            if label == 'candidate':
                counterpart = {entry['path']: entry['overlaySHA256'] for entry in builds['dev173', lane][3]['inputs']}
                require(all(destinations[file] == counterpart[file] for file in (helper, driver)), 'shared stock fixture splices differ across arms')
            builds[label, lane] = prepare_build(arm, folder, path, inputs, inventory + (identity_test,),
                                                'same-run stock diagnostic wire and metrics; not an acceptance sample')

    ledger, result = {}, {}
    stream_cases = {'stream256', 'stream256-cross'}
    artifacts = ('driver.log', 'driver-command.json', 'measurements.json', 'provider-execution.json', 'execution.json',
                 'provider-ready.json', 'gateway-ready.json', 'gateway-attribution-1.json', 'gateway-attribution-2.json')
    wire_files = {role: f'wire-{role}.json' for role in ('gateway', 'client', 'provider')}

    def add(name, folder, files):
        require(name not in ledger and all((folder / file).is_file() and (folder / file).stat().st_size for file in files),
                f'{name}: missing, duplicate or empty stock evidence: {files}')
        ledger[name] = {str((folder / file).relative_to(output)): sha(folder / file) for file in files}

    fixture = output / 'controls' / 'fixed-provider'
    perf.run([provider_wire[1], f'-test.run=^{identity_test}$', '-test.v', '-test.timeout=2m'], provider['source'] / 'backend/server', fixture,
             {'ELYSIA_FLAME_OUTPUT': str(fixture), 'ELYSIA_CONVERSION_HTTP_EXECUTION': 'production'})
    fixed = read(fixture / 'fixture.json')
    fixed_proof = fixed['execution']
    require(fixed['image'] == IMAGE and fixed['request'] == IMAGE_REQUEST
            and fixed['partialWrite']['Complete'] is False and fixed['partialWrite']['Entity']['PendingFrameBytes'] == len(b'data: partial\n')
            and fixed_proof == {'Commit': provider['commit'], 'Compiler': perf.versions.read_production_compiler(provider['source']),
                                'Execution': 'production', 'Packages': fixed_proof['Packages'], 'Policies': None}
            and set(fixed_proof['Packages']) == {CHAT, ANTHROPIC} and all(map(hex_digest, fixed_proof['Packages'].values())),
            'fixed binary fixture identity differs from the pinned provider source')
    write(fixture / 'discrimination.json', stock_wire_controls(require, fixed_proof))
    add('controls/fixed-provider', fixture, ('fixture.json', 'discrimination.json', 'driver.log', 'driver-command.json'))

    for label, arm in arms.items():
        build = builds[label, 'stage-cpu']
        folder = output / 'controls' / label
        result_path = folder / 'scope.json'
        perf.run([build[1], '-test.run=^TestDSL3SupplementContinuousOwnership$', '-test.v', '-test.timeout=2m'], arm['source'] / 'backend/server', folder,
                 {'ELYSIA_DSL3_SUPPLEMENT_MODE': 'stage-cpu', 'ELYSIA_DSL3_SUPPLEMENT_OUTPUT': str(result_path)})
        add(f'controls/{label}/thread-nesting', folder, ('scope.json', 'driver.log', 'driver-command.json'))
        proof = read(result_path)
        require(proof['Commit'] == arm['commit'] and proof['Mode'] == 'stage-cpu' and proof['Stages']['conversion.control-root']['RootIntervalsWithChildren'] == 1,
                f'{label}: missing matched continuous CPU ownership control')

    case_contract = {case: (ANTHROPIC if case == 'image2' else CHAT, target, stream) for case, target, _, stream, _, _ in STOCK_CASES}
    compilers = {name: perf.versions.read_production_compiler(arm['source']) for name, arm in arms.items()}
    wire_identities = {}
    for label, arm in arms.items():
        wire_identities[label] = {}
        for name in ('openai-chat', 'anthropic'):
            spec = read(arm['source'] / f'backend/protocol/builtin/packages/{name}/spec.json')
            wire_identities[label][spec['id']] = {'definitionId': spec['id'], 'family': spec['family'], 'wireVersion': spec['wireVersion'], 'revision': spec['version']}

    def identities(folder, case, label):
        source, target, _ = case_contract[case]
        execution = read(folder / 'execution.json')
        provider_proof = read(folder / 'provider-execution.json')
        ready = {role: read(folder / f'{role}-ready.json') for role in ('gateway', 'provider')}
        require(gateway_proof_matches(execution, arms[label]['commit'], compilers[label], source, target)
                and provider_proof_matches(case, target, provider_proof, fixed_proof)
                and ready['gateway']['Execution'] == execution and ready['provider']['Execution'] == provider_proof
                and all(type(row['PID']) is int and row['PID'] > 0 and re.fullmatch(r'http://127\.0\.0\.1:\d+', row['URL']) for row in ready.values())
                and ready['gateway']['PID'] != ready['provider']['PID'], f'{folder}: wrong actual package, policy, case-specific fixed mock or child PID')
        return execution, provider_proof, ready

    def options_for(case, label, lane, workers, folder, run):
        return perf.settings(arms[label], case, folder) | {'ELYSIA_DSL3_STOCK_MODE': lane, 'ELYSIA_CONVERSION_HTTP_WORKERS': str(workers),
                   'ELYSIA_DSL3_STOCK_TRANSCRIPT': '1', 'ELYSIA_DSL3_STOCK_CASE': case, 'ELYSIA_DSL3_STOCK_RUN': run,
                   'ELYSIA_CONVERSION_HTTP_PROVIDER_BINARY': str(provider_wire[1]),
                   'ELYSIA_CONVERSION_HTTP_PROVIDER_CWD': str(provider['source'] / 'backend/server'),
                   'ELYSIA_CONVERSION_HTTP_PROVIDER_EXECUTION': 'production', 'ELYSIA_CONVERSION_HTTP_PROVIDER_COMMIT': provider['commit']}

    def capture(case, label, lane, workers, *, single=False, negative=False):
        arm = arms[label]
        build = builds[label, 'observe' if lane == 'observe' else 'stage-cpu']
        verify(build, arm)
        verify(provider_wire, provider)
        cell = 'sampled-key-order-control' if negative else 'single-worker' if single else lane
        name = f'{case}/{label}/{cell}'
        folder = output / 'cases' / name
        run = uuid4().hex
        options = options_for(case, label, lane, workers, folder, run) | {'ELYSIA_DSL3_STOCK_LANE': cell}
        if negative:
            options['ELYSIA_DSL3_STOCK_NEGATIVE'] = 'client-key-order'
        require(perf.text('powercfg', '/getactivescheme') == power, 'power plan changed before stock attribution')
        perf.run([build[1], *perf.DRIVER], arm['source'] / 'backend/server', folder, options)
        require(perf.text('powercfg', '/getactivescheme') == power, 'power plan changed during stock attribution')
        add(name, folder, (*artifacts, *wire_files.values()))
        log = (folder / 'driver.log').read_text(encoding='utf-8').splitlines()
        require(log.count('=== RUN   TestConversionFlamegraph') == 1
                and sum(line.startswith('--- PASS: TestConversionFlamegraph (') for line in log) == 1,
                f'{name}: original stock HTTP client/upstream assertions not observed')
        execution, provider_proof, ready = identities(folder, case, label)
        rows = read(folder / 'measurements.json')
        require(len(rows) == 2, f'{name}: missing cold or steady measurement')
        perf.sample(folder, case, perf.BATCH[case], arm['commit'], cpu_floor=0, worker_count=workers)
        require(all(row['Workload'] == ('image' if case == 'image2' else 'small') and row['Mode'] == 'measure' and row['SizeMiB'] == 2
                    and row['Stream'] is (case in stream_cases) for row in rows), f'{name}: unexpected cold or steady workload')
        required = ['conversion.request', 'request.parse', 'decode_request.mapping', 'encode_request.mapping',
                    'conversion.request-dispatch', 'request.final-wire', 'conversion.request-delivery-copy']
        if case in stream_cases:
            required += ['stream.parse', 'conversion.stream-source', 'decode_event.mapping', 'encode_event.mapping',
                         'conversion.stream-output', 'stream.final-wire', 'http.transport.write', 'http.transport.flush']
        else:
            required += ['response.convert', 'response.parse', 'decode_response.mapping', 'encode_response.mapping', 'conversion.response-delivery-copy']
        phases = []
        for index, (row, requests) in enumerate(zip(rows, (1, perf.BATCH[case]), strict=True), 1):
            phase = read(folder / f'gateway-attribution-{index}.json')
            require(phase['phase'] == index and phase['requests'] == requests and phase['statuses'] == {'200': requests}
                    and phase['mode'] == lane and phase['lane'] == cell and phase['pid'] == ready['gateway']['PID']
                    and phase['execution'] == execution and phase['run'] == run and phase['asyncSettled'] == requests
                    and phase['witnesses'] == {f'{run}/{"cold" if index == 1 else "steady"}/{ordinal:04d}': 1 for ordinal in range(1, requests+1)}
                    and phase['ingress']['Bytes'] > 0 and phase['ingress']['Path'] == ('/v1/messages' if case == 'image2' else '/v1/chat/completions')
                    and re.fullmatch(r'[a-f0-9]{64}', phase['ingress']['SHA256']), f'{name}: missing actual matched request bytes or child observations')
            delivery = phase['delivery']
            if case in stream_cases:
                require(delivery['attempted'] == delivery['buffered'] == delivery['flushedWrites']
                        == delivery['committedFrames'] + delivery['markers']
                        and delivery['flushAttempts'] == delivery['flushes'] == delivery['commitGroups'] + delivery['finishFlushes']
                        and delivery['pendingWrites'] == 0 and delivery['committedFrames'] >= requests
                        and delivery['finishFlushes'] == delivery['markers'] == requests
                        and delivery['acceptedWriteBytes'] > 0, f'{name}: invalid actual SSE write/flush/commit sequence')
            else:
                require(not any(delivery.values()), f'{name}: nonstream request used the SSE delivery path')
            metrics = row['Metrics']
            item = {'ingress': phase['ingress'], 'requests': requests, 'workers': row['Workers'], 'statusCounts': phase['statuses'], 'delivery': delivery,
                    'asyncSettled': phase['asyncSettled'],
                    'gatewayProcessDiagnostic': {'userKernelNsPerRequest': metrics['CPUTimeNS'] / requests if metrics['CPUTimeNS'] else 'unmeasured',
                                                 'allocationsPerRequest': metrics['Allocations'] / requests, 'allocatedBytesPerRequest': metrics['Allocated'] / requests,
                                                 'gcCycles': metrics['GCCycles'], 'peakGoHeapBytes': metrics['PeakHeap'],
                                                 'absoluteSampledPeakWorkingSetBytes': metrics['PeakWorkingSet']}}
            if lane == 'stage-cpu':
                require(not phase['traffic'] and not phase['engine'], f'{name}: traffic and CPU probes overlapped')
                item['conversionCpu'] = supplement.measured_stages(name, phase['cpu'], required, requests, unit='Request')
                for stage in ('request.parse', 'request.final-wire') + (() if case in stream_cases else ('response.convert',)):
                    require(phase['cpu'][stage]['ConversionCalls'] >= requests, f'{name}: stage {stage} missed requests')
                require(not phase['cpu'].get('http.transport.flush', {}).get('ConversionCalls'), f'{name}: transport CPU entered conversion')
            elif lane == 'observe':
                require(not phase['cpu'], f'{name}: timing entered the physical lane')
                item['traffic'] = supplement.physical_report(name, phase['traffic'], ['request.parse'])
                require(all(isinstance(item['traffic'][metric], int) for metric in ('observedExplicitByteReads', 'observedExplicitCopiedBytes')),
                        f'{name}: no physical payload witnesses')
                engine = phase['engine']
                if label == 'dev173':
                    required_maps = [stage for stage in required if stage.endswith('.mapping')]
                    require(engine['planDispatches'] and all(engine['regions'].get(stage, {}).get('PlanDispatches', 0) > 0 for stage in required_maps),
                            f'{name}: missing legacy plan-dispatch region')
                else:
                    directions = ('decode_request', 'encode_request')
                    directions += ('decode_event', 'encode_event') if case in stream_cases else ('decode_response', 'encode_response')
                    supplement.require_selected(engine, directions, name)
                item['instructions'] = engine
                item['unmeasured'] = ['complete conversion scan/copy census including opaque library internals', 'thread CPU in this observation binary']
            else:
                require(lane == 'wire-reference' and not phase['cpu'] and not phase['traffic'] and not phase['engine'],
                        f'{name}: independent reference must not enable stage or physical probes')
            phases.append(item)
        records, wire = measured_wire(case, label, lane, cell, workers, folder, run, execution, ready, phases, build, log)
        verify(build, arm)
        verify(provider_wire, provider)
        return {'phases': phases, 'binarySHA256': build[3]['binarySHA256'], 'provider': provider_proof, 'execution': execution, 'sameRunWire': wire}, records

    def measured_wire(case, label, lane, cell, workers, folder, run, execution, ready, phases, build, log):
        arm = arms[label]
        source, target, stream = case_contract[case]
        records, pids = {}, {}
        counts = {'cold': 1, 'warmup': 4, 'steady': perf.BATCH[case]}
        ids = {f'{phase}/{index:04d}' for phase, count in counts.items() for index in range(1, count + 1)}
        for role, file in wire_files.items():
            proof = unique_wire_json((folder / file).read_text(encoding='utf-8'), folder / file)
            pids[role] = proof['PID']
            rows = records[role] = proof['Routes' if role == 'gateway' else 'Exchanges']
            require((proof['Case'], proof['Mode'], proof['Lane'], proof['Role'], proof['Commit'], proof['Run']) ==
                    (case, lane, cell, role, provider['commit'] if role == 'provider' else arm['commit'], run)
                    and type(proof['PID']) is int and proof['PID'] > 0 and (role == 'client' or proof['PID'] == ready[role]['PID'])
                    and exact_witness_keys(rows, ids), f'{folder}: incomplete per-request {role} wire evidence')
        require(len(set(pids.values())) == 3, f'{folder}: wire legs did not come from independent client, gateway and provider processes')
        require(sum(line.strip().endswith(f'stock-wire-driver {run} {pids["client"]}') for line in log) == 1,
                f'{folder}: client receipt not emitted by the measured stock driver')
        sent = {name: {key: value for key, value in phase['ingress'].items() if key != 'Path'} for name, phase in zip(('cold', 'steady'), phases, strict=True)}
        sent['warmup'] = sent['steady']
        for identity in ids:
            client, route, fixed_upstream = (records[role][identity] for role in ('client', 'gateway', 'provider'))
            inbound, outbound = client['Request'], fixed_upstream['Request']
            delivered, provider_response = client['Response'], fixed_upstream['Response']
            wanted_type = 'text/event-stream' if stream else 'application/json'
            require(inbound['Method'] == route['Method'] == outbound['Method'] == 'POST' and inbound['URI'] == route['URI'] == route['Path'] == ROUTE[source]
                    and outbound['URI'] == route['Operation'] == ROUTE[target] and route['Transport'] == ('sse' if stream else 'http_json')
                    and route['Ingress'] == wire_identities[label][source] and route['Target'] == wire_identities[label][target]
                    and route['IngressRevision'] == execution['Packages'][source] and route['TargetRevision'] == execution['Packages'][target]
                    and payload_digest(inbound['Body']) and inbound['Body'] == route['Received'] == sent[identity.split('/')[0]]
                    and payload_digest(outbound['Body']) and outbound['Body'] == route['Sent'], f'{folder}/{identity}: real ingress or fixed-provider route/bytes differ')
            entity = delivered['Entity']
            require(delivered['Status'] == route['Status'] == provider_response['Status'] == 200 and delivered['StatusLine'] == '200 OK' and delivered['Protocol'] == 'HTTP/1.1'
                    and delivered['Headers']['Content-Type'][0].split(';')[0] == provider_response['Headers']['Content-Type'][0].split(';')[0] == wanted_type
                    and 'Content-Encoding' not in delivered['Headers'] and not any((delivered['Trailers'] or {}).values())
                    and delivered['Complete'] and payload_digest(entity['Body']) and entity['PendingFrameBytes'] == 0
                    and (bool(entity['Frames']) is stream)
                    and complete_provider_return(route['ProviderReturn'], provider_response, outbound['URI'], stream),
                    f'{folder}/{identity}: incomplete delivery or provider receive did not match actual writer bytes, frames, trailers and closure')
            require(image_request_matches(inbound, outbound) and provider_response['Entity']['Body'] == {
                'Bytes': len(IMAGE_RESPONSE), 'SHA256': hashlib.sha256(IMAGE_RESPONSE).hexdigest()}
                    if case == 'image2' else 'Image' not in inbound and 'Image' not in outbound,
                    f'{folder}/{identity}: changed inherited 2 MiB image or wrong fixture scope')
        if stream:
            for phase, window in zip(('cold', 'steady'), phases, strict=True):
                responses = [exchange['Response'] for identity, exchange in records['client'].items() if identity.startswith(phase + '/')]
                require(sum(response['Entity']['Body']['Bytes'] for response in responses) == window['delivery']['acceptedWriteBytes']
                        and sum(len(response['Entity']['Frames']) for response in responses) == window['delivery']['flushedWrites'],
                        f'{folder}/{phase}: accepted SSE write bytes or flushed frames were not delivered to the client')
        return records, {'run': run, 'mode': lane, 'lane': cell, 'workers': workers, 'pids': pids, 'counts': counts, 'binarySHA256': build[3]['binarySHA256'],
                         'providerBinarySHA256': provider_wire[3]['binarySHA256'], 'wireFilesSHA256': {role: sha(folder / file) for role, file in wire_files.items()}}

    def retain(case, label, proof):
        arm = arms[label]
        build = builds[label, 'stage-cpu']
        verify(build, arm)
        samples = []
        for index, order in enumerate((('retain-control', 'retain-graph'), ('retain-graph', 'retain-control'))):
            rows = {}
            for mode in order:
                folder = output / 'retained' / case / label / str(index) / mode
                target = folder / 'roots.json'
                options = perf.settings(arm, case, folder) | {'ELYSIA_DSL3_STOCK_MODE': mode, 'ELYSIA_DSL3_STOCK_RETAINED': str(target)}
                perf.run([build[1], '-test.run=^TestDSL3StockCompiledRoots$', '-test.v', '-test.timeout=5m'], arm['source'] / 'backend/server', folder, options)
                add(f'{case}/{label}/retained-{index}-{mode}', folder, ('roots.json', 'driver.log', 'driver-command.json'))
                row = rows[mode] = read(target)
                require(row['mode'] == mode and row['commit'] == arm['commit'] and row['revisions'] == proof['Packages']
                        and all(row[phase] > 0 for phase in ('start', 'cold', 'warm', 'released')), 'retained graph does not match the actual stock loaded revisions')
            graph, control = rows['retain-graph'], rows['retain-control']
            if label == 'candidate':
                require(any(name.startswith('standalone/') and value['MappingInstructions'] > 0
                            for name, value in (graph['instructionInventory'] or {}).items()), 'retained stock graph lacks selected VM artifacts')
            else:
                require(graph['instructionInventory'] == 'not applicable: interpreter has no emitted VM tape', 'legacy emitted fake VM instructions')
            samples.append({'raw': rows, 'signedControlAdjustedHeapBytes': {phase: (graph[phase] - graph['start']) - (control[phase] - control['start'])
                            for phase in ('cold', 'warm', 'released')}})
        verify(build, arm)
        return {'samples': samples, 'scope': 'fresh processes, exact loaded preset revisions and pinned VM direction roots, post-double-GC with independent no-held-root control; signed released residual shows noise; full production runtime ownership unmeasured'}

    for case, _, _, _, workers, _ in STOCK_CASES:
        result[case] = {}
        cross_arm = {}
        for label in arms:
            control, reference = capture(case, label, 'wire-reference', workers)
            captures = {lane: capture(case, label, lane, workers) for lane in ('observe', 'stage-cpu')}
            if workers != 1:
                captures['single-worker'] = capture(case, label, 'stage-cpu', 1, single=True)
            observations = {mode: sample for mode, (sample, _) in captures.items()}
            observed = observations['observe']
            setup = output.parent / 'setup-smoke' / arms[label]['commit'] / case
            require(observed['execution'] == read(setup / 'execution.json') and observed['provider'] == read(setup / 'provider-execution.json'),
                    f'{case}/{label}: diagnostics selected different revisions or policies than the uninstrumented stock setup')
            for mode, (entry, records) in captures.items():
                require(entry['provider'] == observed['provider'] and entry['execution'] == observed['execution']
                        and entry['provider'] == control['provider'] and entry['execution'] == control['execution']
                        and all(left['ingress'] == right['ingress'] and left['delivery'] == right['delivery']
                                for left, right in zip(entry['phases'], control['phases'], strict=True))
                        and match_stock_wire(reference, records),
                        f'{case}/{label}/{mode}: actual measured exchanges differ from the arm-local unprofiled wire reference')
            observations['wireReference'] = control['sameRunWire']
            if case == 'chat-short' and label == 'candidate':
                changed, negative = capture(case, label, 'stage-cpu', workers, negative=True)
                request_id = 'steady/0001'
                clean, altered = (rows['client'][request_id]['Response']['Entity']['Body'] for rows in (reference, negative))
                require(clean['Bytes'] == altered['Bytes'] and clean['SHA256'] != altered['SHA256']
                        and not match_stock_wire(reference, negative), 'measured-side member reorder was admitted')
                negative['client'][request_id]['Response']['Entity']['Body'] = clean
                require(match_stock_wire(reference, negative), 'negative control changed other exchanges or wire boundaries')
                observations['rejectedMeasuredKeyOrderControl'] = changed['sameRunWire']
            cross_arm[label] = {request_id: (row['Request'], reference['provider'][request_id]['Response']) for request_id, row in reference['client'].items()}
            observations['retained'] = retain(case, label, observed['execution'])
            result[case][label] = observations
        old, new = (result[case][label]['observe'] for label in ('dev173', 'candidate'))
        require(old['provider'] == new['provider'] and all(left['ingress'] == right['ingress']
                for left, right in zip(old['phases'], new['phases'], strict=True)), f'{case}: stock mock or actual ingress bytes differ across arms')
        require(cross_arm['dev173'] == cross_arm['candidate'], f'{case}: arms did not send the same input or receive the same fixed provider fixture response')
    expected = {f'{case}/{label}/{lane}' for case in perf.BATCH for label in arms
                for lane in ('observe', 'stage-cpu', 'wire-reference', *(f'retained-{index}-{mode}' for index in range(2) for mode in ('retain-control', 'retain-graph')))}
    expected |= {f'burst4/{label}/single-worker' for label in arms}
    expected |= {f'controls/{label}/thread-nesting' for label in arms}
    expected.add('chat-short/candidate/sampled-key-order-control')
    expected.add('controls/fixed-provider')
    require(set(ledger) == expected and all(set(cell) == {'dev173', 'candidate'} for cell in result.values()), 'incomplete stock case/arm/mode ledger')
    for files in ledger.values():
        require(all(sha(output / file) == digest for file, digest in files.items()), 'stock evidence changed after observation')
    for (label, _), build in builds.items():
        verify(build, arms[label])
    verify(provider_wire, provider)
    write(output / 'observations.json', result)
    manifests = {f'{label}/{lane}': sha(build[0] / 'manifest.json') for (label, lane), build in builds.items()}
    manifests['fixed-provider-wire'] = sha(provider_wire[0] / 'manifest.json')
    write(output / 'run-ledger.json', {'fixtureFiles': fixture_hashes, 'cases': [row[0] for row in STOCK_CASES], 'builds': manifests, 'files': ledger,
        'wireScope': 'same diagnostic invocation, run/role/PID/operation and exact cold/warmup/steady IDs; complete client and actual gateway provider reads/closures, provider accepted writes, ordered SSE frame digests and trailers; compared with separate wire-only reference per arm, never cross-version converted entities',
        'diagnosticOverhead': 'test-only IDs and fixed operation start, provider writer/HTTP reader and client hash/frame probes run in the diagnostic windows, along with request tracking and retained hashes; CPU/alloc/heap are not probe-free or primary; HTTP chunk envelopes/header-line order are not captured; Date and response request-ID values alone masked after checking association',
        'observationsSHA256': sha(output / 'observations.json'), 'acceptanceSamples': 0})


def additional_observations(perf, supplement, output, correctness, approval_binding, power):
    require, sha, read, write = perf.require, perf.sha, perf.read, perf.write
    output.mkdir()
    prior = correctness / 'gateway-supplement'
    fixture_manifest = read(prior / 'fixtures.json')
    fixtures = fixture_manifest['files']
    require(fixture_manifest['generatorSHA256'] == supplement.FIXTURE_TOOL and fixture_manifest['recipeSHA256'] == supplement.FIXTURE_SPEC
            and sha(prior / 'fixtures.json') == approval_binding['fixtureManifestSHA256'], 'wrong supplemental fixture provenance')
    policy = correctness / 'policy-oracle.stdout.log'
    require(sha(policy) == approval_binding['policyOracleSHA256'], 'changed independent policy proof')
    rekeys = supplement.verified_policy_rekeys(policy)
    evidence = read(prior / 'run-ledger.json')
    results, ledger = {}, {}
    cases = tuple(approval_binding['cases'])
    required = {'malformed-tail-v1', 'malformed-after-flush-v1', 'failing-stream-write-v1', 'blocked-stream-write-v1',
                'failed-third-flush-v1', 'concurrent-activation-v1', 'history256k-cross-v1'}
    require(len(set(cases)) == len(cases) and required.issubset(cases), 'missing mandatory additional workload')

    def verify(arm, source, folder, binary, meta):
        require(sha(binary) == meta['binarySHA256'] and sha(folder / 'overlay/overlay.json') == meta['overlaySHA256']
                and sha(folder / 'tag-selection.json') == meta['selectionSHA256'], f'{arm}: additional diagnostic artifacts changed')
        supplement.verify_overlay(source, folder / 'overlay/overlay.json', meta['inputs'])
        require(perf.text('git', 'rev-parse', 'HEAD', cwd=source) == meta['commit'], 'additional source commit changed')
        allowed = prior / 'baseline-allowed.json' if arm == 'baseline' else '-'
        if arm == 'baseline':
            require(all(sha(source / name) == sha(perf.ROOT / name) for name in read(allowed)), 'pinned old harness source changed')
        require(perf.text('node', perf.ROOT / 'scripts/verification/dsl3-tree.mjs', source, meta['tree'], '-', allowed) == meta['workingSHA256'],
                'additional source working bytes changed')
        require(all(sha(prior / 'fixtures' / file) == item['sha256'] for file, item in fixtures.items()), 'additional fixture bytes changed')

    for case in cases:
        reports = {}
        for arm in ('baseline', 'candidate'):
            source = correctness / ('plain-oracle-source' if arm == 'baseline' else 'correctness-source')
            folder = prior / arm / 'timing'
            binary = folder / 'gateway.test.exe'
            manifests = prior / arm / 'binary.json'
            require(sha(manifests) == approval_binding['measurementManifestsSHA256'][arm], 'additional manifest changed')
            meta = read(manifests)['timing']
            verify(arm, source, folder, binary, meta)
            observe_path = prior / 'cases' / case / arm / 'observe/result.json'
            rows = [entry for entry in evidence if entry['case'] == case and entry['arm'] == arm and entry['mode'] == 'observe']
            require(len(rows) == 1 and sha(observe_path) == rows[0]['rawResultSHA256'], 'missing independent observed control')
            observed = read(observe_path)
            samples = {'observe': observed}
            for mode in ('stage-cpu', 'process'):
                cell = output / case / arm / mode
                result = cell / 'result.json'
                require(perf.text('powercfg', '/getactivescheme') == power, 'power plan changed before supplemental diagnostics')
                perf.run([binary, '-test.run=^TestDSL3SupplementProcess$', '-test.v', '-test.timeout=5m'], source / 'backend/server', cell,
                         {'ELYSIA_DSL3_SUPPLEMENT_CASE': case, 'ELYSIA_DSL3_SUPPLEMENT_INPUT': str(prior / 'fixtures'),
                          'ELYSIA_DSL3_SUPPLEMENT_MODE': mode, 'ELYSIA_DSL3_SUPPLEMENT_OUTPUT': str(result)})
                require(perf.text('powercfg', '/getactivescheme') == power, 'power plan changed during supplemental diagnostics')
                row = samples[mode] = read(result)
                require(row['Mode'] == mode and row['Commit'] == meta['commit'] and row['GatewayPID'] > 0,
                        'diagnostic arm provenance changed')
                supplement.compare_transcript(case, observed, row, same_source=True)
                files = ['result.json', 'driver.log', 'driver-command.json']
                if mode == 'process':
                    for role, key in [('provider', 'ProviderPID'), ('client', 'ClientPID')]:
                        ready = f'{role}-ready.json'
                        require(read(cell / ready)['PID'] == row[key], f'{case}/{arm}: diagnostic {role} PID differs from live peer')
                        files += [ready, f'{role}-peer.log']
                ledger[f'{case}/{arm}/{mode}'] = {'resultSHA256': sha(result), 'logSHA256': sha(cell / 'driver.log'),
                                                 'commandSHA256': sha(cell / 'driver-command.json'), 'binarySHA256': sha(binary),
                                                 'evidenceFiles': {file: sha(cell / file) for file in files},
                                                 'independentControlSHA256': sha(observe_path)}
                verify(arm, source, folder, binary, meta)
            reports[arm] = {'measurements': supplement.measured(case, observed, samples['stage-cpu'], samples['process']),
                            'inputSHA256': observed['RequestSHA256'], 'providerSHA256': observed['ProviderSHA256'],
                            'pinnedRevisions': observed['IngressRevisions'], 'settlements': observed['Settlements'],
                            'processScope': 'gateway host PID only: independent child processes own mock and HTTP client; sampler/fault/activation orchestration, provider receive and request witnesses, hashing/frame segmentation and control IPC remain in the gateway PID. Aborted bodies are recorded as observed prefixes, not complete returns.'}
            if case == 'concurrent-activation-v1':
                require(len(set(observed['IngressRevisions'] or [])) == 2, 'activation missed old/new ingress generations')
                retained_path = prior / 'cases' / case / arm / 'retention/result.json'
                records = [entry for entry in evidence if entry['case'] == case and entry['arm'] == arm and entry['mode'] == 'retention']
                require(len(records) == 1 and sha(retained_path) == records[0]['rawResultSHA256'], 'retained activation control drift')
                reports[arm]['separateGCCheckpoints'] = read(retained_path)['Retained']
        for mode in ('stage-cpu', 'process'):
            old, new = (read(output / case / arm / mode / 'result.json') for arm in ('baseline', 'candidate'))
            supplement.compare_transcript(case, old, new, rekeys)
        results[case] = reports
    require(len(ledger) == 4 * len(cases), 'supplemental case/arm/mode coverage is incomplete')
    socket = approval_binding['socket']['case']
    require(socket == 'ws-cross-session-v1', 'wrong socket fixture')
    results[socket] = {}
    for arm in ('baseline', 'candidate'):
        source = correctness / ('plain-oracle-source' if arm == 'baseline' else 'correctness-source')
        folder = prior / arm / 'timing'
        binary = folder / 'gateway.test.exe'
        meta = read(prior / arm / 'binary.json')['timing']
        verify(arm, source, folder, binary, meta)
        observe_path = prior / 'cases' / socket / arm / 'observe/result.json'
        raw = [entry['rawResultSHA256'] for entry in evidence if (entry['case'], entry['arm'], entry['mode']) == (socket, arm, 'observe')]
        require(raw == [sha(observe_path)], 'socket correctness evidence missing or changed')
        before = read(observe_path)
        cell = output / socket / arm / 'stage-cpu'
        result = cell / 'result.json'
        require(perf.text('powercfg', '/getactivescheme') == power, 'power plan changed before socket diagnostics')
        perf.run([binary, '-test.run=^TestDSL3SupplementSocketProcess$', '-test.v', '-test.timeout=5m'], source / 'backend/server', cell,
                 {'ELYSIA_DSL3_SUPPLEMENT_CASE': socket, 'ELYSIA_DSL3_SUPPLEMENT_INPUT': str(prior / 'fixtures'),
                  'ELYSIA_DSL3_SUPPLEMENT_MODE': 'stage-cpu', 'ELYSIA_DSL3_SUPPLEMENT_OUTPUT': str(result)})
        require(perf.text('powercfg', '/getactivescheme') == power, 'power plan changed during socket diagnostics')
        after = read(result)
        remove = {'Mode', 'Commit', 'Engine', 'Traffic', 'StageCPU'}
        require(after['Mode'] == 'stage-cpu' and after['Commit'] == meta['commit']
                and {key: value for key, value in before.items() if key not in remove} == {key: value for key, value in after.items() if key not in remove},
                'socket timing changed writes, ordered payloads or settlement')
        results[socket][arm] = {'threadCpu': supplement.measured_socket_stages(socket, after), 'physicalRegions': before['Engine'],
                                'processCpuHeapRSS': 'unmeasured for this multi-peer socket fixture'}
        ledger[f'{socket}/{arm}/stage-cpu'] = {'evidenceFiles': {file: sha(cell / file) for file in ('driver.log', 'driver-command.json', 'result.json')},
                                                'binarySHA256': sha(binary), 'independentControlSHA256': sha(observe_path)}
        verify(arm, source, folder, binary, meta)
    require(len(ledger) == 4 * len(cases) + 2, 'missing matched socket timing')
    for key, entry in ledger.items():
        require(all(sha(output / key / file) == digest for file, digest in entry['evidenceFiles'].items()), 'supplemental evidence changed after capture')
    write(output / 'observations.json', results)
    write(output / 'run-ledger.json', {'cases': list(results), 'evidence': ledger, 'observationsSHA256': sha(output / 'observations.json'), 'acceptanceSamples': 0})
