import argparse
import importlib.util
import json
import math
import os
from pathlib import Path
import re
import shutil
import statistics
import subprocess
import sys
import time
import uuid
from datetime import datetime, timezone


ROOT = Path(__file__).resolve().parents[2]
PROJECT = Path(r'G:\projects\other_projects\Elysia-conversion-20261126')
REVIEW_ROUND = {'round': 'batch-audit-01-fix15', 'startingTree': '7abe97592d5c16f53dca078f06241d67ac808a65',
                'freshAfter': '2026-11-27T12:10:46Z'}
PINNED = {
    'provider': '88bc92375e22f4a29aa59d86953d0a0d2a3080c7',
    'dev173': 'e033c423d54a015583aec2243d7a0dccf87281b3',
    'deploy': '0ed2abca5e1cf5be35ffd55e43bdd353fb9bba66',
}
PINNED_TREES = {
    PINNED['provider']: 'f656c210e0dda32a3c49f1fdd435260d570f8b67',
    PINNED['dev173']: '4fd85c42040d23ccdf7fee52f2089893f455c0d4',
    PINNED['deploy']: '9de33dad200291116173d03acae13d9f01e82009',
}
BATCH = {'chat-short': 1536, 'history256k': 96, 'stream256-cross': 32, 'image2': 40,
         'chat-anthropic': 1536, 'tools32': 384, 'burst4': 3072, 'stream256': 32}
ORDER = ['AB', 'BA', 'AB', 'BA', 'AB', 'BA']
COOLDOWN_MS = 1000
CPU_FLOOR = 250_000_000
GO_VERSION = 'go version go1.27.3 windows/amd64'
RUNTIME = {'GOMAXPROCS': os.environ.get('GOMAXPROCS', ''), 'GOGC': '100', 'GOMEMLIMIT': '2GiB', 'GOOS': 'windows', 'GOARCH': 'amd64',
           'GOAMD64': 'v1', 'CGO_ENABLED': '0', 'GOFLAGS': '', 'GOEXPERIMENT': '', 'GOWORK': 'off',
           'GOTOOLCHAIN': 'local', 'GOENV': 'off'}
DRIVER = ['-test.run=^TestConversionFlamegraph$', '-test.v', '-test.timeout=20m']
ENV = {key: value for key, value in os.environ.items() if not key.startswith(('ELYSIA_', 'PLAYWRIGHT_', 'PROTOCOL_E2E_'))
       and key not in {'GODEBUG', 'GOTRACEBACK', 'GOCOVERDIR', 'GORACE', 'NODE_OPTIONS', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY'}}
ENV['ELYSIA_API_OPEN_BROWSER'] = 'false'


def load_module(name, path):
    loader = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(loader)
    loader.loader.exec_module(module)
    return module


def require(condition, detail):
    if not condition:
        raise RuntimeError(detail)


def read(path):
    return json.loads(path.read_text(encoding='utf-8-sig'))


def write(path, value):
    path.write_text(json.dumps(value, indent=2) + '\n', encoding='utf-8')


def sha(path):
    return versions.digest(path)


def text(*argv, cwd=ROOT):
    return subprocess.check_output(argv, cwd=cwd, env=ENV, text=True).strip()


def run(argv, cwd, folder, env=None, *, log='driver'):
    folder.mkdir(exist_ok=True, parents=True)
    argv = list(map(str, argv))
    write(folder / f'{log}-command.json', {'argv': argv, 'cwd': str(cwd), 'environment': env or {}})
    with (folder / f'{log}.log').open('xb') as output:
        subprocess.run(argv, cwd=cwd, env=ENV | (env or {}), stdout=output, stderr=subprocess.STDOUT,
                       check=True, timeout=1260, creationflags=subprocess.CREATE_NO_WINDOW)


def tree(source, commit, expected=None):
    require(text('git', 'rev-parse', 'HEAD', cwd=source) == commit, f'{source}: wrong source commit')
    identity = text('git', 'rev-parse', 'HEAD^{tree}', cwd=source)
    require((not expected or identity == expected) and identity == PINNED_TREES.get(commit, identity), f'{source}: wrong tree')
    require(not text('git', 'status', '--porcelain=v1', '--ignored', '--untracked-files=all', '--', 'backend', cwd=source),
            f'{source}: generated or untracked backend inputs')
    digest = text('node', ROOT / 'scripts/verification/dsl3-tree.mjs', source, identity)
    require(re.fullmatch('[a-f0-9]{64}', digest), 'working byte attestation missing')
    return identity, digest


def prep(source, commit, output, candidate_tree=None):
    identity, working = tree(source, commit, candidate_tree)
    run(['node', ROOT / 'scripts/benchmark-performance.mjs', '--execution=production', '--mode=measure', '--prepare-only',
         f'--source={source}', f'--expect-commit={commit}', f'--expect-tree={identity}', f'--output={output}',
         f'--cases={",".join(BATCH)}', '--requests=32', '--repeats=1', '--idle-ms=1000', '--seconds=12'],
        ROOT, output.parent, log=output.name + '-prepare')
    return prepared(source, commit, output, identity, working)


def prepared(source, commit, output, identity, working):
    report = read(output / 'report.json')
    binary = output / 'server.test.exe'
    runtime = {'GOMAXPROCS': RUNTIME['GOMAXPROCS'] or 'auto', 'GOGC': '100', 'GOMEMLIMIT': '2GiB', 'pgo': 'off', 'tags': [],
               'httpFramework': 'hertz', 'transport': 'standard'}
    require(report['status'] == 'prepared-not-measured' and report['commit'] == commit and report['tree'] == identity
            and report['worktree'] == '' and report['go'] == GO_VERSION and report['runtime'] == runtime
            and report['goEnvironment'] == {key: RUNTIME[key] for key in ('GOOS', 'GOARCH', 'GOAMD64', 'CGO_ENABLED', 'GOEXPERIMENT')}
            and sha(binary) == report['binarySHA256'] and not report['provider'] and not report['results'],
            f'{output}: invalid or instrumented primary preparation')
    require(report['buildInfo'] == text('go', 'version', '-m', binary) and f'server.AppCommit={commit}' in report['buildInfo'],
            f'{output}: wrong binary build settings')
    require(list(report['fixtureSettings']) == list(BATCH) and all(step['name'] == 'build' and step['code'] == 0 for step in report['steps'])
            and len(report['steps']) == 1, f'{output}: unexpected cases or preparation steps')
    require(tree(source, commit, identity) == (identity, working), 'prepared working inputs drifted')
    return {'commit': commit, 'tree': identity, 'working': working, 'source': source, 'binary': binary, 'report': report}


def sample(folder, scenario, requests, commit, *, standalone=False, cpu_floor=CPU_FLOOR, worker_count=None):
    proof = read(folder / 'execution.json')
    require(proof['Execution'] == 'production' and proof['Commit'] == commit and proof['Compiler'] and proof['Packages'] and proof['Policies'],
            f'{folder}: missing exact execution provenance')
    rows = read(folder / 'measurements.json')
    require(len(rows) == 2 and rows[0]['Phase'] == 'first-request' and rows[0]['Requests'] == 1
            and rows[0]['Workers'] == 1 and len(rows[0]['Observations']) == 1, f'{folder}: missing cold request')
    row = rows[1]
    workers = worker_count if worker_count is not None else 4 if scenario == 'burst4' else 1
    require(row['Phase'] == ('burst' if workers == 4 else 'steady') and row['Mode'] == 'measure' and row['Workers'] == workers
            and row['Stream'] == scenario.startswith('stream') and row['SizeMiB'] == 2 and row['Requests'] == row['UpstreamCalls'] == requests
            and row['ElapsedMS'] > 0 and math.isfinite(row['ElapsedMS']) and row['SettledElapsedMS'] >= row['ElapsedMS']
            and 0 < row['StartedUnixNS'] < row['FinishedUnixNS'] and len(row['Observations']) == requests,
            f'{folder}: wrong workload or incomplete calls')
    require(len(row['Recovery']) == 4 and row['Recovery'][-1]['IdleMS'] >= COOLDOWN_MS,
            f'{folder}: full cooldown not witnessed')
    metrics = row['Metrics']
    cpu = metrics['CPUTimeNS']
    require(row['Before']['CPUTimeNS'] == 0 and cpu % 100 == 0 and cpu >= cpu_floor and metrics['PeakWorkingSet'] > 0,
            f'{folder}: invalid Windows process CPU/working set or CPU floor not met ({cpu} ns)')
    if not standalone:
        require(metrics['ActiveRequests'] == metrics['QueueDepth'] == metrics['QueuedPayloadBytes'] == 0 and metrics['PeakHeap'] > 0,
                f'{folder}: gateway did not settle or heap peak unavailable')
    return {'gatewayCpuNsPerRequest': cpu / requests, 'requestsPerSecond': requests * 1000 / row['ElapsedMS'],
            'peakWorkingSetBytes': metrics['PeakWorkingSet'], 'peakHeapBytes': 'unmeasured' if standalone else metrics['PeakHeap'],
            'allocationsPerRequest': 'unmeasured' if standalone else metrics['Allocations'] / requests,
            'allocatedBytesPerRequest': 'unmeasured' if standalone else metrics['Allocated'] / requests, 'gcCycles': metrics['GCCycles'],
            'conversionStageCpu': 'unmeasured', 'physicalScanCopy': 'unmeasured', 'retainedCompiledHeap': 'unmeasured',
            'measuredWindowUnixNs': [row['StartedUnixNS'], row['FinishedUnixNS']], 'recoveryIdleMs': row['Recovery'][-1]['IdleMS']}


def checked_arm(arm):
    require(sha(arm['binary']) == arm['report']['binarySHA256'], 'prepared binary changed')
    require(tree(arm['source'], arm['commit'], arm['tree']) == (arm['tree'], arm['working']), 'prepared working bytes changed')


def settings(arm, scenario, output):
    return arm['report']['fixtureSettings'][scenario] | {'ELYSIA_FLAME_OUTPUT': str(output), 'ELYSIA_FLAME_REQUESTS': str(BATCH[scenario]),
                                                        'ELYSIA_CONVERSION_HTTP_EXECUTION': 'production'}


def primary_sample(arm, provider, scenario, folder, *, smoke=False):
    checked_arm(arm)
    checked_arm(provider)
    options = settings(arm, scenario, folder) | {'ELYSIA_CONVERSION_HTTP_PROVIDER_BINARY': str(provider['binary']),
        'ELYSIA_CONVERSION_HTTP_PROVIDER_CWD': str(provider['source'] / 'backend/server'),
        'ELYSIA_CONVERSION_HTTP_PROVIDER_EXECUTION': 'production', 'ELYSIA_CONVERSION_HTTP_PROVIDER_COMMIT': provider['commit']}
    count = (4 if scenario == 'image2' else 32) if smoke else BATCH[scenario]
    options['ELYSIA_FLAME_REQUESTS'] = str(count)
    run([arm['binary'], *DRIVER], arm['source'] / 'backend/server', folder, options)
    return sample(folder, scenario, count, arm['commit'], cpu_floor=0 if smoke else CPU_FLOOR)


def pair(output, execute, power_scheme):
    observations = []
    previous_finish = None
    for index, order in enumerate(ORDER, 1):
        row = {}
        for label in order:
            folder = output / f'P{index:02d}' / label
            folder.mkdir(parents=True)
            require(text('powercfg', '/getactivescheme') == power_scheme, 'active Windows power plan changed before measurement')
            row[label] = execute(label, folder)
            require(text('powercfg', '/getactivescheme') == power_scheme, 'active Windows power plan changed during measurement')
            start, finish = row[label]['measuredWindowUnixNs']
            require(previous_finish is None or start - previous_finish >= COOLDOWN_MS * 1_000_000,
                    'paired windows overlapped or did not honor the preregistered cooldown')
            previous_finish = finish
            write(folder / 'sample.json', row[label])
        observations.append(row)
        write(output / 'completed-pairs.json', observations)
    return observations


def standalone_history(label, directory, arms, provider, driver):
    arm = arms[label]
    require(sha(arm['binary']) == arm['sha256'], 'standalone binary changed')
    tree(arm['source'], arm['commit'], arm['tree'])
    checked_arm(provider)
    checked_arm(driver)
    options = settings(driver, 'history256k', directory)
    children = versions.Children()
    proxy, metrics = None, None
    try:
        ready = directory / 'provider-ready.json'
        provider_env = options | {'ELYSIA_CONVERSION_HTTP_ROLE': 'provider', 'ELYSIA_CONVERSION_HTTP_READY': str(ready)}
        mock = children.start([str(provider['binary']), '-test.run=^TestConversionHTTPProcess$'], provider['source'] / 'backend/server',
                              ENV | provider_env, directory / 'provider.log')
        provider_address = versions.wait_file(ready, mock)
        require(provider_address['Execution']['Commit'] == provider['commit'], 'wrong mock provider process')
        port = versions.free_port()
        origin = f'http://127.0.0.1:{port}'
        config = directory / 'config.json'
        write(config, {'host': '127.0.0.1', 'port': port, 'panelAccessToken': versions.TOKEN, 'enablePprof': True,
                       'databasePath': str(directory / 'app.sqlite3'), 'logDatabasePath': str(directory / 'logs.sqlite3'),
                       'logLevel': 'error', 'openBrowserOnStart': False, 'modelCatalog': {'enabled': False},
                       'outbound': {'deniedIpRanges': []}, 'usageLog': {'bodyMaxKB': 0, 'externalizeMedia': False}})
        command = [str(arm['binary']), '-config', str(config)]
        write(directory / 'gateway-command.json', {'argv': command, 'binarySHA256': arm['sha256'], 'commit': arm['commit']})
        gateway = children.start(command, directory, ENV | {'ELYSIA_PARENT_STDIN': '1'}, directory / 'gateway.log')
        health = versions.wait_gateway(origin, gateway)
        require(re.fullmatch(r'[a-f0-9]{7,40}', health['commit']) and arm['commit'].startswith(health['commit']), 'wrong actual gateway build')
        versions.PACKAGE_VERSION, versions.DSL_VERSION = arm['versions']
        documents = versions.read_production_packages(arm['source'])
        compiler = versions.read_production_compiler(arm['source'])
        configured = versions.configure_production_gateway(origin, provider_address['URL'], {}, directory, documents, compiler, arm['commit'])
        metrics = versions.ProcessMetrics(gateway.pid, origin, None)
        proxy = versions.serve_metrics(metrics)
        external = directory / 'external.json'
        write(external, {'provider': provider_address, 'gateway': {'URL': origin, 'Metrics': f'http://127.0.0.1:{proxy.server_port}',
                                                                  'PID': gateway.pid, 'Execution': configured['execution']}})
        options |= {'ELYSIA_CONVERSION_HTTP_EXTERNAL': str(external), 'ELYSIA_FLAME_GATEWAY_PATH': configured['route']['ingressPath']}
        run([driver['binary'], *DRIVER], driver['source'] / 'backend/server', directory, options)
        require(configured == versions.read_production_configuration(origin, documents, compiler, arm['commit'], {}), 'standalone bindings drifted')
        result = sample(directory, 'history256k', BATCH['history256k'], arm['commit'], standalone=True)
    finally:
        if proxy:
            proxy.shutdown()
            proxy.server_close()
        if metrics:
            metrics.close()
        exited = children.close()
        write(directory / 'children.json', exited)
    require(exited and all(row['exitCode'] == 0 for row in exited), 'standalone or provider exited abnormally')
    require(sha(arm['binary']) == arm['sha256'], 'standalone binary changed during run')
    return result


def ratios(observations):
    keys = ['gatewayCpuNsPerRequest', 'requestsPerSecond', 'peakWorkingSetBytes', 'peakHeapBytes',
            'allocationsPerRequest', 'allocatedBytesPerRequest', 'gcCycles']
    result = {}
    for key in keys:
        values = [row['B'][key] / row['A'][key] if isinstance(row['A'][key], (int, float)) and row['A'][key]
                  and isinstance(row['B'][key], (int, float)) else None
                  for row in observations]
        result[key] = {'BOverA': values, 'median': statistics.median(values) if all(value is not None for value in values) else 'unmeasured'}
    return result


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--correctness', type=Path, required=True)
    parser.add_argument('--approval', type=Path, required=True)
    parser.add_argument('--dev173-source', type=Path, required=True)
    parser.add_argument('--provider-source', type=Path, required=True)
    parser.add_argument('--deploy-source', type=Path, required=True)
    parser.add_argument('--deploy-binary', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    args = argparse.Namespace(**{key: value.resolve() for key, value in vars(args).items()})
    require(os.name == 'nt' and all(path.is_relative_to(PROJECT) for path in [ROOT, *vars(args).values()]), 'assigned Windows G: workspace required')
    lock = PROJECT / 'validation.lock'
    require(not os.path.lexists(lock), 'validation.lock exists; inspect its owner, do not bypass it')
    require(all(ENV.get(key, '') == value for key, value in RUNTIME.items()) and text('go', 'version') == GO_VERSION
            and text('node', '--version') == 'v24.11.0', 'source the isolated env.ps1 and select pinned Node before proceeding')
    for key in ('GOROOT', 'GOPATH', 'GOCACHE', 'GOMODCACHE', 'GOTMPDIR', 'TEMP', 'TMP', 'APPDATA', 'LOCALAPPDATA'):
        require(Path(ENV[key]).resolve().is_relative_to(PROJECT), f'{key} outside the isolated workspace')
    go = Path(shutil.which('go', path=ENV['PATH'])).resolve()
    require(go == PROJECT / 'toolchains/go/bin/go.exe' and text('go', 'env', 'GOTELEMETRY') == 'off', 'wrong Go executable or telemetry setting')
    correctness_path = args.correctness / 'correctness-receipt.json'
    receipt, approval = read(correctness_path), read(args.approval)
    require(all(receipt[key] == value for key, value in REVIEW_ROUND.items())
            and approval['authorized'] is True and approval['correctnessReceiptSHA256'] == sha(correctness_path)
            and approval['runnerSHA256'] == sha(Path(__file__)) and approval['memoryMetric'] == 'absolute-sampled-peak-working-set'
            and receipt['tree'] == (args.correctness / 'correctness-completed.tree').read_text().strip()
            and receipt['goVersion'] == GO_VERSION and receipt['goSHA256'] == sha(go)
            and receipt['nodeVersion'] == 'v24.11.0' and receipt['nodeSHA256'] == sha(Path(shutil.which('node', path=ENV['PATH']))),
            'missing exact correctness, toolchain identity and separate performance approval')
    review_path = args.correctness / 'independent-review.json'
    review = read(review_path)
    packet = args.correctness / 'review-packet'
    runner = args.correctness / 'windows-correctness-runner.ps1'
    require(sha(review_path) == receipt['independentReviewSHA256'] and review['round'] == receipt['round'] and review['tree'] == receipt['tree']
            and review['kind'] == 'independent-implementation-review' and review['result'] == 'fully-reviewed'
            and review['windowsCorrectnessRunnerSHA256'] == receipt['runnerSHA256'] == sha(runner)
            and sha(packet / 'independent-review.json') == sha(review_path)
            and text('node', ROOT / 'scripts/verification/dsl3-review.mjs', packet, review_path, runner, packet / 'transfer-candidate.sh',
                     receipt['tree'], 'transferred', receipt['round'], receipt['startingTree'], receipt['freshAfter']) == receipt['tree'],
            'missing independent exact-tree review or runner bytes')
    supplement_path = args.correctness / 'gateway-supplement/supplement-completed.json'
    supplement = read(supplement_path)
    builtin_path = supplement_path.with_name('builtin-http-ledger.json')
    builtin = read(builtin_path)
    required_inventory = read(args.correctness / 'required-inventory.json')
    tag_seals = ('old-frozen-tag-selection', 'old-paired-tag-selection', 'candidate-tag-selection')
    ledgers = ('ordinary-packages.stdout.log', 'race-packages.stdout.log', 'ordinary-tests.json', 'full-race-tests.json')
    require(receipt['ledgers'] == {name: sha(args.correctness / name) for name in ledgers}
            and sha(args.correctness / 'browser-provenance.json') == receipt['browserProvenanceSHA256']
            and sha(args.correctness / 'required-inventory.json') == receipt['requiredInventorySHA256']
            and required_inventory['taggedSetup'] == {label: sha(args.correctness / (label + '.json')) for label in tag_seals}
            and sha(supplement_path) == receipt['supplementReceiptSHA256']
            and sha(supplement_path.with_name('metrics.json')) == supplement['metricsSHA256']
            and sha(supplement_path.with_name('run-ledger.json')) == supplement['runLedgerSHA256']
            and sha(supplement_path.with_name('measurement-coverage.json')) == supplement['measurementCoverageSHA256']
            and sha(builtin_path) == supplement['builtinHTTPLedgerSHA256']
            and builtin['orderedCrossDirections'] == 12 and builtin['selfDirections'] == 4 and len(set(builtin['leaves'])) == 32
            and sha(supplement_path.with_name('builtin-http-inputs.json')) == builtin['fixtureSHA256']
            and set(builtin['arms']) == {'baseline', 'candidate'} and all(
                set(row['files']) == {'driver-command.json', 'driver.log', 'result.json'} and all(
                    sha(builtin_path.parent / 'builtin-http' / arm / file) == digest for file, digest in row['files'].items())
                for arm, row in builtin['arms'].items())
            and supplement['measurementManifestsSHA256'] == {arm: sha(supplement_path.parent / arm / 'binary.json') for arm in ('baseline', 'candidate')}
            and all(supplement[key] == receipt[key] for key in (*REVIEW_ROUND, 'tree', 'commit'))
            and supplement['reviewSHA256'] == receipt['independentReviewSHA256'] and supplement['runnerSHA256'] == receipt['runnerSHA256'],
            'required test inventory or same-run gateway supplement evidence drifted')
    candidate_source = args.correctness / 'correctness-source'
    require(ROOT == candidate_source, 'run only from the attested correctness source')
    candidate = prepared(candidate_source, receipt['commit'], args.correctness / 'correctness-performance-binary', receipt['tree'], receipt['workingSHA256'])
    require(candidate['report']['binarySHA256'] == receipt['performanceBinarySHA256'] and candidate['report']['sourceSHA256'] == receipt['performanceSourceSHA256'],
            'candidate performance binary not approved by correctness')
    deploy_tree, _ = tree(args.deploy_source, PINNED['deploy'])
    deploy = approval['deploy']
    deploy_record = Path(deploy['evidencePath']).resolve()
    require(deploy_record.is_relative_to(PROJECT) and sha(deploy_record) == deploy['evidenceSHA256'], 'deployment provenance receipt missing or changed')
    deploy_identity = read(deploy_record)
    require(deploy['commit'] == PINNED['deploy'] and deploy['tree'] == deploy_tree and deploy['binarySHA256'] == sha(args.deploy_binary)
            and all(deploy[field] == deploy_identity[field] for field in ('kind', 'commit', 'tree', 'binarySHA256'))
            and deploy['kind'] in {'verified-deployed-binary', 'approved-reproducible-deployment-equivalent'},
            'an independently approved deploy executable/equivalence record is required; HEAD is not deploy')
    candidate_release = args.correctness / 'release-source/dist/standalone/elysia-api-windows-amd64.exe'
    release_info = text('go', 'version', '-m', candidate_release)
    deploy_info = text('go', 'version', '-m', args.deploy_binary)
    require(sha(candidate_release) == receipt['releaseBinarySHA256'] and all(re.search(r'\bgo1\.27\.3\b', info)
            and all(f'{key}={RUNTIME[key]}' in info for key in ('GOOS', 'GOARCH', 'GOAMD64', 'CGO_ENABLED'))
            for info in [release_info, deploy_info]) and 'vcs.revision=' + receipt['commit'] in release_info
            and ('vcs.revision=' + PINNED['deploy'] in deploy_info or 'server.AppCommit=' + PINNED['deploy'][:8] in deploy_info),
            'incorrect standalone executable/toolchain identity')
    lock.mkdir()
    owner = {'lease': uuid.uuid4().hex, 'parentPID': os.getpid(), 'purpose': 'fix15-performance',
             'startedAt': datetime.now(timezone.utc).isoformat(), 'output': str(args.output)}
    owner_path = lock / 'owner.json'
    with owner_path.open('x', encoding='utf-8') as file:
        json.dump(owner, file)
    created = False
    try:
        args.output.mkdir(parents=True)
        created = True
        provider = prep(args.provider_source, PINNED['provider'], args.output / 'provider')
        baseline = prep(args.dev173_source, PINNED['dev173'], args.output / 'dev173')
        shared = ['go.mod', 'go.sum'] + [f'server/{name}_test.go' for name in (
            'conversion_flamegraph', 'conversion_flamegraph_matrix', 'conversion_http_performance', 'conversion_execution',
            'conversion_provider', 'performance_external', 'protocol_load', 'protocol_load_windows', 'conversion_memory_windows',
            'performance_review', 'logging_memory_review', 'continuation_performance')]
        inputs = {}
        for name in shared:
            hashes = {sha(arm['source'] / 'backend' / name) for arm in (candidate, baseline, provider)}
            require(len(hashes) == 1, f'different primary fixture or dependency: {name}')
            inputs[name] = hashes.pop()
        require(candidate['report']['fixtureSettings'] == baseline['report']['fixtureSettings'] == provider['report']['fixtureSettings'], 'primary fixture environment differs')
        stock_runner = load_module('attribution_stock', Path(__file__).with_name('dsl3-windows-stock.py'))
        stock_arms = {'dev173': baseline, 'candidate': candidate}
        perf = sys.modules[__name__]
        stock_runner.stock_cases(perf, stock_arms, provider)
        modules = [tuple(line.strip() for line in arm['report']['buildInfo'].splitlines() if line.strip().startswith('dep\t'))
                   for arm in (candidate, baseline, provider)]
        require(modules[0] and modules[0] == modules[1] == modules[2], 'linked dependency identities differ')
        arm_info = {label: {'commit': arm['commit'], 'tree': arm['tree'], 'binarySHA256': arm['report']['binarySHA256']}
                    for label, arm in [('candidate', candidate), ('dev173', baseline), ('provider', provider)]}
        power_scheme = text('powercfg', '/getactivescheme')
        write(args.output / 'schedule.json', {'runtime': RUNTIME, 'go': GO_VERSION, 'node': 'v24.11.0', 'pgo': 'off',
              'order': ORDER, 'caseOrder': list(BATCH), 'batch': BATCH, 'warmup': 4, 'cold': 1, 'cooldownMs': COOLDOWN_MS,
              'cpuFloorNs': CPU_FLOOR, 'thresholds': {'throughputBOverA': 4, 'peakWorkingSetBOverA': 0.5, 'historyCpuBOverDeploy': 1 / 3.5},
              'candidateReleaseSHA256': receipt['releaseBinarySHA256'], 'deploy': deploy, 'arms': arm_info,
              'fixtureFiles': inputs, 'fixtureSettings': candidate['report']['fixtureSettings'],
              'powerScheme': power_scheme, 'machine': ENV['COMPUTERNAME'], 'approvalSHA256': sha(args.approval)})
        setup = args.output / 'setup-smoke'
        setup.mkdir()
        for arm in (baseline, candidate):
            for scenario in BATCH:
                primary_sample(arm, provider, scenario, setup / arm['commit'] / scenario, smoke=True)
        write(setup / 'complete.json', {'status': 'setup-only', 'cases': list(BATCH), 'acceptanceSamples': 0})
        standalones = {'A': {'source': args.deploy_source, 'binary': args.deploy_binary, 'sha256': deploy['binarySHA256'],
                             'commit': PINNED['deploy'], 'tree': deploy_tree, 'versions': (4, 2)},
                       'B': {'source': candidate_source, 'binary': candidate_release, 'sha256': receipt['releaseBinarySHA256'],
                             'commit': receipt['commit'], 'tree': receipt['tree'], 'versions': (5, 3)}}
        history = ratios(pair(args.output / 'history256k-deploy', lambda label, folder: standalone_history(label, folder, standalones, provider, candidate), power_scheme))
        history_passed = history['gatewayCpuNsPerRequest']['median'] <= 1 / 3.5
        write(args.output / 'history-gate.json', {'ratios': history, 'passed': history_passed, 'kind': 'prospective-current-tree-stop-gate',
                                                  'historicalCancellationAB': 'unmeasured', 'originalRequestOnlyDecision': 'unmeasured',
                                                  'conversionStageCpu': 'unmeasured in uninstrumented lane'})
        require(history_passed, 'STOP: current history256k gateway CPU/request exceeds deploy/3.5')
        results = {}
        for scenario in BATCH:
            measured = ratios(pair(args.output / scenario, lambda label, folder: primary_sample({'A': baseline, 'B': candidate}[label], provider, scenario, folder), power_scheme))
            passed = measured['requestsPerSecond']['median'] >= 4 or measured['peakWorkingSetBytes']['median'] <= 0.5
            results[scenario] = {'ratios': measured, 'passed': passed}
            write(args.output / 'primary-gates.json', results)
        primary_passed = all(result['passed'] for result in results.values())
        if primary_passed:
            write(args.output / 'primary-complete.json', {'status': 'passed', 'tree': receipt['tree'], 'historyGate': True, 'primaryScenarios': list(BATCH),
                                                          'supplement': 'separate lane; not implied by primary success'})
        supplement_runner = load_module('attribution_supplement', Path(__file__).with_name('dsl3-windows-supplement.py'))
        stock_runner.instrumented_stock(perf, supplement_runner, args.output / 'stock-attribution', stock_arms, provider, inputs, power_scheme)
        stock_runner.additional_observations(perf, supplement_runner, args.output / 'additional-attribution', args.correctness, supplement, power_scheme)
        require(primary_passed, 'one or more scenarios missed both contractual bars')
    except Exception as error:
        if created:
            write(args.output / 'first-failure.json', {'reason': str(error)})
        raise
    finally:
        require(read(owner_path) == owner, 'validation lock owner changed; leaving lock intact')
        owner_path.unlink()
        lock.rmdir()


if __name__ == '__main__':
    versions = load_module('versions', ROOT / 'scripts/performance-versions.py')
    main()
