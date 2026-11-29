import argparse
from copy import deepcopy
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil


ROOT = Path(__file__).resolve().parents[2]
INPUTS = ROOT / 'backend/server/testdata/dsl3-supplement-overlay'
BASELINE = '88bc92375e22f4a29aa59d86953d0a0d2a3080c7'
FIXTURE_TOOL = 'c21af71c631627fe882aabf55fb318b5e04a4f04218aea22f6591a88ae2ffcd5'
FIXTURE_SPEC = '3257371920b4c1fd333f3e0e632c1c7f16b3b73b8f6ad5af151c0d3ffeb19d00'
TAG = 'conversion_supplement_gateway'
REQUIRED_GATEWAY_TESTS = ('TestDSL3SupplementProcess', 'TestDSL3SupplementSocketProcess', 'TestDSL3SupplementArtifactProcess',
                          'TestDSL3SupplementCompilationRoots', 'TestDSL3SupplementContinuousOwnership', 'TestDSL3SupplementPeerProcess',
                          'TestDSL3SupplementUsageSettlement', 'TestDSL3SupplementBuiltinGatewayMatrix')
BUILTINS = {
    'openai-chat': ('openai-chat-completions', '/v1/chat/completions', '/v1/chat/completions'),
    'openai-responses': ('openai-responses', '/v1/responses', '/v1/responses'),
    'anthropic': ('anthropic-messages', '/v1/messages', '/v1/messages'),
    'google-generate-content': ('google-generate-content', '/v1beta/models/{model}:generateContent', '/v1beta/models/{model}:streamGenerateContent'),
}


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


perf = load('perf', Path(__file__).with_name('dsl3-windows-performance.py'))
perf.versions = load('versions', ROOT / 'scripts/performance-versions.py')
require, read, write, sha = perf.require, perf.read, perf.write, perf.sha


def replace(source, anchor, edit, count=1):
    require(source.count(anchor) == count, f'overlay anchor expects {count} matches: {anchor}')
    return source.replace(anchor, edit)


def after_function(source, prefix, statement):
    matches = re.findall(r'^' + re.escape(prefix) + r'[^\n]*\{\n', source, re.MULTILINE)
    require(len(matches) == 1, f'overlay function missing or ambiguous: {prefix}')
    return replace(source, matches[0], matches[0] + '\t' + statement + '\n')


GO_TOKEN = re.compile(r'''//[^\n]*|/\*[\s\S]*?\*/|`[^`]*`|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|\w+|:=|\+\+|\+=|[^\s]''')
GO_FUNCTION = re.compile(r'^func\s+(?:\([^\n]*?\)\s+)?(\w+)(?:\[[^\n]*?\])?\(', re.MULTILINE)


def tokens(text):
    return [token for token in GO_TOKEN.finditer(text) if not token[0].startswith(('//', '/*'))]


def functions(text, lexed):
    offsets = {token.start(): index for index, token in enumerate(lexed) if token[0] == 'func'}
    for match in GO_FUNCTION.finditer(text):
        if match.start() not in offsets:
            continue
        depth, start, previous = 0, None, None
        for index in range(offsets[match.start()] + 1, len(lexed)):
            token = lexed[index][0]
            if token == '{' and not depth and previous not in ('struct', 'interface'):
                start = index
            depth += (token in ('(', '[', '{')) - (token in (')', ']', '}'))
            if not depth and start is not None:
                yield match, start, index
                break
            previous = token


def function_span(source, prefix):
    lexed = tokens(source)
    bodies = [(lexed[start].end(), lexed[end].start()) for match, start, end in functions(source, lexed)
              if source.startswith(prefix, match.start())]
    require(len(bodies) == 1, f'overlay function missing or ambiguous: {prefix}')
    return bodies[0]


def in_function(source, prefix, edit):
    start, end = function_span(source, prefix)
    return source[:start] + edit(source[start:end]) + source[end:]


def check_counter_scopes(source, label):
    if 'supplementReads' not in source:
        return
    lexed = tokens(source)
    sites = {index for index, token in enumerate(lexed) if token[0] == 'supplementReads'}
    covered = set()
    for match, start, end in functions(source, lexed):
        indices = sorted(index for index in sites if start < index < end)
        if not indices:
            continue
        declarations = [index for index in indices if lexed[index + 1][0] == ':=']
        require(declarations == [start + 1]
                and [token[0] for token in lexed[start + 1:start + 10]] == ['supplementReads', ':=', '0', 'defer', 'func', '(', ')', '{', 'noteSupplementTraffic']
                and len(indices) >= 3 and len([index for index in indices[1:] if lexed[index + 1][0] == ')']) == 1
                and all(lexed[index + 1][0] in (')', '++', '+=') for index in indices[1:]),
                f'{label}/{match[1]}: expected local read declaration, deferred reporter and increments in the same body')
        covered.update(indices)
    require(sites == covered, f'{label}: supplemental counter outside a named body')


def windows_selected(relative, source):
    stem = Path(relative).stem.removesuffix('_test')
    system = {'aix', 'android', 'darwin', 'dragonfly', 'freebsd', 'hurd', 'illumos', 'ios', 'js', 'linux', 'netbsd',
              'openbsd', 'plan9', 'solaris', 'wasip1', 'windows', 'zos'}
    arch = {'386', 'amd64', 'arm', 'arm64', 'loong64', 'mips', 'mipsle', 'mips64', 'mips64le', 'ppc64', 'ppc64le', 'riscv64', 's390x', 'wasm'}
    suffix = stem.split('_')[-2:]
    if suffix[-1] in arch:
        if suffix.pop() != 'amd64':
            return False
    if suffix and suffix[-1] in system and suffix[-1] != 'windows':
        return False
    active = {'windows', 'amd64', 'amd64.v1', 'gc', TAG, *(f'go1.{minor}' for minor in range(1, 28))}
    for constraint in re.findall(r'^//go:build (.*)$', source, re.M):
        condition = re.sub(r'[\w.]+', lambda token: str(token[0] in active), constraint)
        condition = condition.replace('&&', ' and ').replace('||', ' or ').replace('!', ' not ').strip()
        require(re.fullmatch(r'(?:True|False|and|or|not|[()\s])+', condition), f'bad build constraint in {relative}')
        if not eval(condition, {'__builtins__': {}}, {}):
            return False
    return True


def parameter_count(lexed, start):
    depth, count, previous = 0, 0, '('
    for token in lexed[start + 1:]:
        value = token[0]
        if not depth and value == ')':
            return count + (previous not in ('(', ','))
        if not depth and value == ',':
            count += 1
        depth += (value in ('(', '[', '{')) - (value in (')', ']', '}'))
        previous = value
    raise RuntimeError('unterminated watched Go call')


def check_selected_symbols(backend, replacements):
    watched = re.compile(r'^(?:[A-Za-z]*[Ss]upplement\w+|publishSnapshot|newRegistrySnapshot|admitPreset|embeddedPresets|'
                         r'embeddedPresetPackage|compilationKey|TokenCountRequestProtocol)$')
    indexed = {}
    for package in ('protocol', 'relay', 'server'):
        paths = set((backend / package).glob('*.go')) | {path for path in replacements if path.parent == backend / package}
        files = {}
        signatures = {}
        for path in sorted(paths):
            text = replacements.get(path)
            if text is None:
                text = path.read_text(encoding='utf-8')
            if not windows_selected(path.name, text):
                require(path not in replacements, f'overlay target not selected: {path}')
                continue
            files[path] = text
            if re.search(r'^var embeddedPresets = sync\.OnceValue\(func\(\)', text, re.M):
                signatures.setdefault('embeddedPresets', set()).add((False, 0))
            for match in GO_FUNCTION.finditer(text):
                name = match[1]
                if watched.fullmatch(name):
                    lexed = tokens(text[match.end() - 1:]) if path in replacements else tokens(text[match.end() - 1:text.find('\n', match.end())])
                    if not any(token[0] == ')' for token in lexed):
                        lexed = tokens(text[match.end() - 1:])
                    signatures.setdefault(name, set()).add((path.name.endswith('_test.go'), parameter_count(lexed, 0)))
        indexed[package] = signatures
        package_members = set(re.findall(r'^\s*(?:func|type|const|var)?\s*([A-Z]\w*)\b', '\n'.join(files.values()), re.M))
        if package == 'protocol':
            protocol_members = package_members
        for path, text in files.items():
            if path not in replacements:
                continue
            check_counter_scopes(text, str(path))
            lexed = tokens(text)
            declarations = {match.start(1) for match in GO_FUNCTION.finditer(text)}
            for index, token in enumerate(lexed[:-1]):
                name = token[0]
                if index >= 2 and package != 'protocol' and lexed[index-2][0] == 'protocol' and lexed[index-1][0] == '.':
                    require(name in protocol_members, f'{path}: protocol.{name} is not in the effective Windows source')
                if not watched.fullmatch(name) or token.start() in declarations:
                    continue
                paren = index + 1
                if lexed[paren][0] == '[':
                    while paren < len(lexed) and lexed[paren][0] not in (']', '{', ';'):
                        paren += 1
                    paren += 1
                if paren >= len(lexed) or lexed[paren][0] != '(':
                    continue
                qualifier = lexed[index - 2][0] if index >= 2 and lexed[index - 1][0] == '.' else None
                external = qualifier in indexed and qualifier != package
                available = (indexed[qualifier] if external else signatures).get(name, set())
                if not external and index and lexed[index - 1][0] == '.':
                    available = available | set().union(*(table.get(name, set()) for table in indexed.values()))
                argc = parameter_count(lexed, paren)
                require(any(arity == argc and (not test_only or path.name.endswith('_test.go') and not external) for test_only, arity in available),
                        f'{path}: unresolved watched call {name}/{argc} in effective Windows source ({available})')


def stock_wire_process(text, *, provider):
    def child(body):
        body = replace(body, '\tsize := conversionHTTPInt(t, "ELYSIA_CONVERSION_HTTP_MIB", 31, 31)',
                       '\twire := supplementNewStockWire(t, role)\n\tdefer wire.save()\n'
                       '\tsize := conversionHTTPInt(t, "ELYSIA_CONVERSION_HTTP_MIB", 31, 31)')
        if provider:
            body = replace(body, 'httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {\n\t\t\t\tcalls.Add(1)',
                           'httptest.NewServer(wire.wrapProvider(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {\n\t\t\t\tcalls.Add(1)', count=2)
            return replace(body, '\n\t\t\t}))', '\n\t\t\t})))', count=2)
        return replace(body, '\t\t\tstock.serve(ctx, c)', '\t\t\twire.recordRoute(ctx, c, func(ctx context.Context) { stock.serve(ctx, c) })')
    return in_function(text, 'func TestConversionHTTPProcess(', child)


def stock_wire_driver(text):
    def driver(body):
        body = replace(body, 'client := &http.Client{Timeout: 5 * time.Minute}',
                       'client := &http.Client{Timeout: 5 * time.Minute}\n\twire := supplementNewStockWire(t, "client")\n'
                       '\tif wire == nil { t.Fatal("wire measurement requires its explicit selector") }\n'
                       '\tt.Logf("stock-wire-driver %s %d", wire.Run, wire.PID)\n\tdefer wire.save()')
        body = replace(body, 'call := func() (observation flameCallMeasurement, result error)',
                       'call := func(phase string, ordinal int) (observation flameCallMeasurement, result error)')
        body = replace(body, 'request.Header.Set("Authorization", "Bearer "+flameToken)\n\t\t\tif continuation != nil',
                       'request.Header.Set("Authorization", "Bearer "+flameToken)\n\t\t\tsupplementStockTraceRequest(request, phase, ordinal)\n\t\t\tif continuation != nil')
        body = replace(body, 'defer response.Body.Close()\n\t\t\tvar captured bytes.Buffer',
                       'closed := false\n\t\t\tdefer func() { if !closed { response.Body.Close() } }()\n\t\t\tvar captured bytes.Buffer')
        body = replace(body, 'output := captured.Bytes()', 'output := captured.Bytes()\n'
                       '\t\t\tif err := response.Body.Close(); err != nil { return observation, err }\n'
                       '\t\t\tclosed = true\n\t\t\twire.clientResult(request, []byte(body), output, response)')
        body = replace(body, 'observation, err := call()', 'observation, err := call("cold", 1)')
        body = replace(body, 'for range warmup {\n\t\t\tif _, err := call();', 'for index := range warmup {\n\t\t\tif _, err := call("warmup", index+1);')
        return replace(body, 'batch[index], err = call()', 'batch[index], err = call("steady", index+1)')
    return in_function(text, 'func TestConversionFlamegraph(', driver)


def stock_provider_overlay(source, output):
    output.mkdir()
    backend = source / 'backend'
    helper = 'server/conversion_http_performance_test.go'
    templates = {f'server/dsl3_supplement_{name}': INPUTS / name for name in ('stock_wire_route.go', 'stock_wire_test.go')}
    templates['relay/dsl3_supplement_http_receive.go'] = INPUTS / 'http_receive.go'
    manifest, replacements = [], {}
    for name, template in {helper: None, **templates}.items():
        destination = backend / name
        require((template is None) == destination.exists(), f'provider overlay destination drift: {name}')
        content = stock_wire_process(destination.read_text(encoding='utf-8'), provider=True) if template is None else template.read_text(encoding='utf-8')
        replacement = output / name.replace('/', '__')
        replacement.write_bytes(content.encode('utf-8'))
        replacements[destination] = replacement
        manifest.append({'path': name, 'overlaySHA256': sha(replacement), 'originalSHA256': sha(destination) if template is None else None})
    check_selected_symbols(backend, {name: replacement.read_text(encoding='utf-8') for name, replacement in replacements.items()})
    path = output / 'overlay.json'
    write(path, {'Replace': {str(name): str(replacement) for name, replacement in replacements.items()}})
    write(output / 'inputs.json', manifest)
    return path, manifest


def overlay(arm, source, output, *, physical, stock=False, transcript=False):
    require(arm in ('baseline', 'candidate', 'dev173') and (arm != 'dev173' or stock), 'wrong overlay ABI')
    require(transcript == stock, 'all stock diagnostic modes require same-run wire capture')
    output.mkdir()
    replacements = {}
    manifest = {}

    def target(relative, updated, original=None):
        require(original is not None or not (source / 'backend' / relative).exists(), f'overlay addition shadows a source file: {relative}')
        path = output / relative.replace('/', '__')
        content = updated.encode('utf-8') if isinstance(updated, str) else updated
        check_counter_scopes(content.decode('utf-8'), relative)
        path.write_bytes(content)
        replacements[str(source / 'backend' / relative)] = str(path)
        manifest[relative] = {'path': relative, 'overlaySHA256': sha(path), 'originalSHA256': sha(original) if original is not None else None}

    def edit(relative, updated):
        original = source / 'backend' / relative
        previous = Path(replacements[str(original)]) if str(original) in replacements else original
        target(relative, updated(previous.read_text(encoding='utf-8')), original)

    templates = ('stock_test.go', 'hooks.go') if stock else ('gateway_test.go', 'hooks.go', 'peer_test.go', 'retained_test.go', 'session_test.go', 'settlement.go', 'builtin_gateway_test.go')
    templates += ('stock_wire_route.go', 'stock_wire_test.go')
    for name in templates:
        relative = ('server/dsl3_supplement_' + name)
        require(not (source / 'backend' / relative).exists(), f'overlay additions cannot replace tracked files: {relative}')
        text = (INPUTS / name).read_text(encoding='utf-8')
        if name == 'stock_test.go':
            prefix = 'func TestDSL3SupplementContinuousOwnership(t *testing.T) '
            control = (INPUTS / 'gateway_test.go').read_text(encoding='utf-8')
            start, end = function_span(control, prefix)
            text += '\n' + prefix + '{' + control[start:end] + '}\n'
        target(relative, text)
    target('relay/dsl3_supplement_http_receive.go', (INPUTS / 'http_receive.go').read_bytes())
    def receive_http(body):
        body = replace(body, 'return transport.sendStreamRequest(request, time.Duration(idleMillis)*time.Millisecond)',
                       'response, err := transport.sendStreamRequest(request, time.Duration(idleMillis)*time.Millisecond)\n'
                       '\t\tsupplementObserveHTTPReceive(request, response)\n\t\treturn response, err')
        return replace(body, 'response, err := client.Do(request)',
                       'response, err := client.Do(request)\n\tsupplementObserveHTTPReceive(request, response)')
    edit('relay/protocol_transport.go', lambda text: in_function(text, 'func (transport *ProtocolTransport) SendProtocolRequest(', receive_http))
    edit('server/gateway_route.go', lambda text: after_function(text, 'func (s *Server) prepareGatewayPlan(',
         'supplementStockWireIngress(ctx, ingress, path, body)'))
    edit('server/gateway_protocol.go', lambda text: in_function(text, 'func (s *Server) forwardGateway(', lambda body:
         replace(body, 'candidate.model.APIKey, candidate.operation, body,',
                 'candidate.model.APIKey, supplementStockWireSend(ctx, candidate.operation, candidate.compiled, body), body,')))
    edit('protocol/operation_metadata.go', lambda text: after_function(text, 'func (options EvaluationContext) WithOperation(',
         'const wirePrefix = "req_1795651200000000000_"\n\tif len(id) == len(wirePrefix)+8 && id[:len(wirePrefix)] == wirePrefix { startedAt = 1795651200 }'))
    if not stock:
        def usage_batch(body):
            body = replace(body, '\t\tpersist(batch)', '\t\twindow := supplementSettlementProbe(writer)\n'
                           '\t\tmask := window.beforeSupplementUsage(batch)\n\t\tpersist(batch)')
            return replace(body, '\t\tclear(batch)', '\t\tclear(batch)\n\t\twindow.afterSupplementUsage(mask)')
        edit('server/usage_writer.go', lambda text: in_function(text, 'func (writer *usageWriterState) run(', usage_batch))
    implementation = 'baseline' if arm == 'dev173' else arm
    target('server/dsl3_supplement_implementation.go', (INPUTS / f'{implementation}_test.go').read_bytes())
    target('protocol/dsl3_stage_supplement_probe.go', (INPUTS / 'stage_probe.go').read_bytes())
    artifact = (INPUTS / ('stock_artifact.go' if stock else 'artifact_probe.go')).read_text(encoding='utf-8')
    if stock and arm == 'candidate':
        artifact = replace(artifact, 'service.snapshot.Store(&registrySnapshot{entries: entries})', 'service.snapshot.Store(newRegistrySnapshot(entries, nil))')
        artifact = replace(artifact, '\treturn nil, "not applicable: interpreter has no emitted VM tape"', '''    plans := supplementPinnedExecutables(ctx, view, ingressID, targetID)
    return plans, supplementCompiledInstructionInventory(view, plans)''')
    if arm == 'candidate':
        target('protocol/dsl3_instruction_supplement_probe.go', (INPUTS / 'instruction_probe.go').read_bytes())
        if not stock:
            artifact = replace(artifact, '&registrySnapshot{entries: map[string]*Compiled{}}', 'newRegistrySnapshot(map[string]*Compiled{}, nil)')
            artifact = replace(artifact, 'service.snapshot.Store(&registrySnapshot{entries: entries})', 'service.publishSnapshot(entries, nil)')
            artifact = replace(artifact, 'return "not applicable: old interpreter has no fused instruction tape"',
                               'return supplementCompiledInstructionInventory(view, plans)')
            artifact = replace(artifact, '\treturn nil\n}', '\treturn supplementPinnedExecutables(ctx, view, ingressID, targetID)\n}')
            artifact = replace(artifact, '\treturn plans, keys\n}', '''    for _, id := range view.IDs() {
        compiled, _ := view.Pin(id)
        if compiled != nil { plans = append(plans, supplementPinnedExecutables(ctx, view, id, id)...) }
    }
    return plans, 0
}''')
    target('protocol/dsl3_artifact_supplement_probe.go', artifact)
    def socket_gateway(text):
        for method in ('serveGatewaySession', 'runGatewaySession'):
            text = after_function(text, f'func (s *Server) {method}(', 'ctx, finishSocketProbe := supplementAttachSocket(ctx)\n\tdefer finishSocketProbe()')
        return text
    if not stock:
        edit('server/gateway_session.go', socket_gateway)
    def measure(text, call, ctx, stage, result, helper='supplementProtocolMeasure'):
        return replace(text, call, f'{helper}({ctx}, "{stage}", func() ({result}, error) {{ return {call} }})')

    def policy_stages(text, receiver):
        for method, stage in [('Request', 'request'), ('Response', 'response'), ('Event', 'event')]:
            text = after_function(text, f'func ({receiver} *CompiledConversion) {method}(',
                                  f'defer supplementProtocolStage(ctx, "{stage}.policy")()')
        return text

    request_parse = 'protocol.ParseObservedValue(ctx, protocol.DecodeRequest, body)' if arm == 'candidate' else 'protocol.ParseValue(body)'
    edit('server/gateway_route.go', lambda text: replace(measure(
        after_function(text, 'func (s *Server) prepareGatewayPlan(', 'defer supplementStage(ctx, "request.prepare-including-routing")()'),
        request_parse, 'ctx', 'request.parse', 'protocol.Value', 'supplementMeasure'),
        '\tinput, err := supplementMeasure(ctx, "request.parse",',
        '\tdefer supplementStage(ctx, "conversion.request")()\n\tinput, err := supplementMeasure(ctx, "request.parse",'))
    edit('server/conversion_probe.go', lambda text: after_function(text, 'func (s *Server) loadProviderConversionEvidence(',
         'defer supplementStage(ctx, "outside.binding-evidence")()'))
    edit('server/protocol_source_stream.go', lambda text: replace(text, '\tframes, err := source.state.Push(source.ctx, value, metadata)',
         '\tdefer supplementStage(source.ctx, "conversion.stream-source")()\n\tframes, err := source.state.Push(source.ctx, value, metadata)'))
    edit('server/protocol_source_stream.go', lambda text: after_function(text, 'func (source *protocolSourceStream) Finish(',
         'defer supplementStage(source.ctx, "conversion.stream-source-finish")()'))
    edit('protocol/wire_stream_validation.go', lambda text: after_function(text, 'func (v *WireStreamValidation) consume(',
         'defer supplementProtocolStage(ctx, string(v.direction)+".wire-check")()'))
    final_consume = 'consumeTransformed' if arm == 'candidate' else 'ConsumeTransformed'
    edit('protocol/delivery_range_stream.go', lambda text: after_function(text, 'func (validation *WireStreamValidation) ' + final_consume + '(',
         'defer supplementProtocolStage(ctx, "stream.final-wire")()'))
    event_parse = 'ParseObservedValue(ctx, DecodeEvent, raw)' if arm == 'candidate' else 'ParseValue(raw)'
    edit('protocol/transport_http.go', lambda text: measure(text, event_parse, 'ctx', 'stream.parse', 'Value'))
    if not stock:
        socket_parse = 'ParseObservedValue(ctx, direction, frame.Payload)' if arm == 'candidate' else 'ParseValue(frame.Payload)'
        edit('protocol/session_adapter.go', lambda text: measure(text, socket_parse, 'ctx', 'session.parse', 'Value'))
    edit('protocol/continuation_input.go', lambda text: after_function(text, 'func (compiled *Compiled) ExtractContinuations(',
         'defer supplementProtocolStage(ctx, "request.continuation-input")()'))

    def session_threads(text):
        text = measure(text, 'translator.Convert(ctx, packet.origin, packet.frame)', 'ctx', 'session.translate-including-host', '[]SessionFrame')
        text = measure(text, 'encoder.EncodeFailure(deadline, failure)', 'deadline', 'conversion.session-failure', 'SessionFrame')
        text = replace(text, 'if err := translator.Finish(); err != nil {',
                       'leaveFinish := supplementProtocolStage(ctx, "conversion.session-finish")\n'
                       '\terr := translator.Finish()\n\tleaveFinish()\n\tif err != nil {')
        for method in ('readSessionFrames', 'writeSessionFrames'):
            text = replace(text, f'return {method}(ctx, endpoint.connection,',
                           f'return {method}(supplementSessionWorker(ctx, endpoint.origin), endpoint.connection,')
        text = replace(text, 'frame, err := connection.Read(deadline)',
                       'leaveRead := supplementProtocolStage(deadline, supplementSessionTransportStage(deadline, "session.transport.read"))\n'
                       '\t\tframe, err := connection.Read(deadline)\n\t\tleaveRead()')
        text = replace(text, '\terr = connection.Write(deadline, packet.frame)',
                       '\tleaveWrite := supplementProtocolStage(deadline, supplementSessionTransportStage(deadline, "session.transport.write"))\n'
                       '\t\terr = connection.Write(deadline, packet.frame)\n\t\tleaveWrite()')
        if arm == 'candidate':
            text = replace(text, '\t\t\tpacket.frame.delivered()',
                           '\t\t\tleaveDelivery := supplementProtocolStage(ctx, supplementSessionTransportStage(ctx, "conversion.session-delivered"))\n'
                           '\t\t\tpacket.frame.delivered()\n\t\t\tleaveDelivery()')
        return text

    if not stock:
        edit('protocol/session_transport.go', session_threads)
    def stream(text):
        text = replace(text, 'err = protocol.ReadFrames(ctx, response.Body, candidate.operation,',
                       'supplementBindWriter(stream.ctx, stream.writer)\n\terr = protocol.ReadFrames(ctx, response.Body, candidate.operation,')
        text = after_function(text, 'func (stream *gatewayStream) finish(', 'defer supplementStage(stream.ctx, "conversion.stream-finish")()')
        text = after_function(text, 'func (stream *gatewayStream) ' + ('emitWithOptions(' if arm == 'candidate' else 'emit('),
                              'defer supplementStage(stream.ctx, "conversion.stream-output")()')
        call = 'protocol.WriteFrame(stream.writer, stream.plan.operation, frame)' if arm == 'dev173' else 'stream.writeFrame(frame)'
        text = replace(text, call, f'supplementWrite(stream.ctx, false, func() error {{ return {call} }})')
        text = in_function(text, 'func (stream *gatewayStream) finish(', lambda body:
                           replace(body, 'stream.writer.Flush()', 'supplementFinishFlush(stream.ctx, stream.writer)'))
        text = replace(text, 'stream.writer.Flush()', 'supplementFlush(stream.ctx, stream.writer)')
        text = replace(text, 'eventstream.Write(stream.writer, "", marker)', 'supplementWrite(stream.ctx, true, func() error { return eventstream.Write(stream.writer, "", marker) })')
        return replace(text, 'else if _, err := fmt.Fprintln(stream.writer, marker); err != nil {',
                       'else if err := supplementWrite(stream.ctx, true, func() error { _, err := fmt.Fprintln(stream.writer, marker); return err }); err != nil {')
    if arm == 'candidate':
        edit('server/gateway_request.go', lambda text: replace(text,
             'options.ResolveRequestScope = func(request *protocol.Request) (protocol.Scope, error) {',
             'options.ResolveRequestScope = func(request *protocol.Request) (protocol.Scope, error) {\n'
             '\t\tdefer supplementStage(ctx, "outside.route-binding")()'))
        edit('server/gateway_request.go', lambda text: replace(text,
             'candidate.conversion, err = conversions.resolve(plan.ingress, candidate.compiled, candidate.model, candidate.operationName, candidate.operation.Transport)',
             'leaveResolver := supplementStage(ctx, "outside.policy-resolution")\n'
             '\tcandidate.conversion, err = conversions.resolve(plan.ingress, candidate.compiled, candidate.model, candidate.operationName, candidate.operation.Transport)\n\tleaveResolver()'))
        edit('protocol/conversion_apply.go', lambda text: policy_stages(text, 'c'))
        edit('protocol/conversion_evaluate.go', lambda text: after_function(text, 'func (c *CompiledConversion) TransformWire(',
             'defer supplementProtocolStage(ctx, "wire.policy")()'))
        def vm_document_stages(text):
            for method, direction in [('decodeRequestValue', 'decode_request'), ('EncodeRequestValue', 'encode_request'),
                                      ('DecodeResponseValue', 'decode_response'), ('EncodeResponseValue', 'encode_response'),
                                      ('decodeEvents', 'decode_event'), ('encodeEvent', 'encode_event')]:
                stage = 'string(direction)+".mapping"' if method in ('decodeEvents', 'encodeEvent') else f'"{direction}.mapping"'
                text = after_function(text, f'func (compiled *Compiled) {method}(', f'defer supplementProtocolStage(ctx, {stage})()')
            return in_function(text, 'func (compiled *Compiled) DecodeResponse(', lambda body:
                measure(body, 'ParseObservedValue(ctx, DecodeResponse, body)', 'ctx', 'response.parse', 'Value'))
        edit('protocol/runtime.go', vm_document_stages)
        edit('protocol/event_frame.go', lambda text: after_function(text, 'func (compiled *Compiled) encodeCheckedFrame(',
             'defer supplementProtocolStage(ctx, string(direction)+".mapping")()'))
        if physical:
            edit('protocol/vm_runtime.go', lambda text: replace(text,
                 'if simple := program.bytecode.Code[program.bytecode.Entries[root]].Op;',
                 'supplementStandaloneTape(program, state)\n\tif simple := program.bytecode.Code[program.bytecode.Entries[root]].Op;'))
        edit('server/gateway_stream.go', lambda text: replace(stream(text), 'protocol.ObserveFrameCommit(stream.ctx, len(frames))',
             'protocol.ObserveFrameCommit(stream.ctx, len(frames))\n\tsupplementCommit(stream.ctx, len(frames))'))
        edit('server/gateway_request_wire.go', lambda text: after_function(text, 'func (candidate gatewayCandidate) finalizeRequestWire(',
             'defer supplementStage(ctx, "request.final-wire")()'))
        def vm_response(text):
            text = replace(text, 'semantic, err := candidate.compiled.DecodeResponse(ctx, body, options)',
                           'leaveConversion := supplementCloseOnce(supplementStage(ctx, "response.convert"))\n\tdefer leaveConversion()\n'
                           '\tsemantic, err := candidate.compiled.DecodeResponse(ctx, body, options)')
            return replace(text, 'c.Data(http.StatusOK, "application/json", output.Bytes())',
                           'leaveConversion()\n\tresponseBytes := supplementResponseBytes(ctx, output)\n\tc.Data(http.StatusOK, "application/json", responseBytes)')
        edit('server/gateway_response.go', vm_response)
    else:
        edit('protocol/conversion_apply.go', lambda text: policy_stages(text, 'c'))
        edit('server/gateway_route.go', lambda text: replace(text,
             'options.ResolveRequestScope = func(request *protocol.Request) (protocol.Scope, error) {',
             'options.ResolveRequestScope = func(request *protocol.Request) (protocol.Scope, error) {\n'
             '\t\tdefer supplementStage(ctx, "request.binding-excluded")()'))
        edit('server/gateway_route.go', lambda text: replace(text,
             'candidate.conversion, err = conversions.resolve(ingress, candidate.compiled, candidate.model, candidate.operationName, candidate.operation.Transport)',
             'leaveResolver := supplementStage(ctx, "outside.policy-resolution")\n'
             '\t\tcandidate.conversion, err = conversions.resolve(ingress, candidate.compiled, candidate.model, candidate.operationName, candidate.operation.Transport)\n\t\tleaveResolver()'))
        target('protocol/dsl3_legacy_supplement_probe.go', (INPUTS / 'legacy_probe.go').read_bytes())
        def document_stages(text):
            for method, direction in [('DecodeRequestValue', 'decode_request'), ('EncodeRequestValue', 'encode_request'),
                                      ('DecodeResponse', 'decode_response'), ('EncodeResponseValue', 'encode_response')]:
                text = after_function(text, f'func (compiled *Compiled) {method}(', f'defer supplementProtocolStage(ctx, "{direction}.mapping")()')
            return replace(text, 'defer supplementProtocolStage(ctx, "decode_response.mapping")()\n\tinput, err := ParseValue(body)',
                           'defer supplementProtocolStage(ctx, "decode_response.mapping")()\n'
                           '\tinput, err := supplementProtocolMeasure(ctx, "response.parse", func() (Value, error) { return ParseValue(body) })')
        edit('protocol/runtime.go', document_stages)
        def event_stages(text):
            for method in ('decodeFrame', 'encodeCheckedFrame'):
                text = after_function(text, f'func (compiled *Compiled) {method}(', 'defer supplementProtocolStage(ctx, string(direction)+".mapping")()')
            return text
        edit('protocol/event_frame.go', event_stages)
        edit('server/gateway_request_wire.go', lambda text: after_function(text, 'func (candidate gatewayCandidate) finalizeRequestWire(', 'defer supplementStage(ctx, "request.final-wire")()'))
        def old_response(text):
            text = replace(text, 'semantic, err := candidate.compiled.DecodeResponse(ctx, body, options)',
                 'leaveConversion := supplementCloseOnce(supplementStage(ctx, "response.convert"))\n\tdefer leaveConversion()\n'
                 '\tsemantic, err := candidate.compiled.DecodeResponse(ctx, body, options)')
            text = replace(text, 'record.FirstByteMs = time.Since(record.StartedAt).Milliseconds()',
                           'leaveConversion()\n\trecord.FirstByteMs = time.Since(record.StartedAt).Milliseconds()')
            return replace(text, 'c.Data(http.StatusOK, "application/json", wireValue.Bytes())',
                           'responseBytes := supplementResponseBytes(ctx, wireValue)\n\tc.Data(http.StatusOK, "application/json", responseBytes)')
        edit('server/gateway_response.go', old_response)
        edit('server/protocol_source_stream.go', lambda text: replace(text, 'source.wireValidation.DecodeFrame(source.ctx, frame.Value, source.options)',
             'supplementMeasure(source.ctx, "stream.decode-and-check", func() (*protocol.EventFrame, error) { return source.wireValidation.DecodeFrame(source.ctx, frame.Value, source.options) })'))
        def old_stream(text):
            text = replace(stream(text), 'if continuation != nil {\n\t\treturn continuation.binding.CommitDelivery()\n\t}\n\treturn nil',
                           'if continuation != nil {\n\t\tif err := continuation.binding.CommitDelivery(); err != nil {\n\t\t\treturn err\n\t\t}\n\t}\n\tsupplementCommit(stream.ctx, len(frames))\n\treturn nil')
            return replace(text, 'stream.plan.ingress.EncodeConvertedFrame(stream.ctx, decoded, acceptedEvents, stream.options)',
                           'supplementMeasure(stream.ctx, "stream.encode", func() ([]protocol.Value, error) { return stream.plan.ingress.EncodeConvertedFrame(stream.ctx, decoded, acceptedEvents, stream.options) })')
        edit('server/gateway_stream.go', old_stream)
        if physical:
            edit('protocol/plan_output.go', lambda text: after_function(text, 'func (plan *compiledOutputPlan) buildNode(', 'legacySupplementDispatch(state.ctx)'))
    if stock:
        def instrument_process(text):
            text = replace(text, '\t\t\t\treturn address\n', '''				if address.PID != command.Process.Pid { t.Fatal("stock evidence must come from the actual child PID") }
				if err := os.WriteFile(filepath.Join(os.Getenv("ELYSIA_FLAME_OUTPUT"), role+"-ready.json"), raw, 0600); err != nil { t.Fatal(err) }
				return address
''')
            text = replace(text, 'var closeGateway func()', 'var closeGateway func()\n\tvar stock *supplementStockGateway')
            text = replace(text, '\t\tdefaultGatewayPackages(t, server)',
                           '\t\tdefaultGatewayPackages(t, server)\n\t\tstock = newSupplementStockGateway(server)')
            text = replace(text, '\t\t\tc.Next(ctx)\n\t\t})\n\t\tif raw :=',
                           '\t\t\tstock.serve(ctx, c)\n\t\t})\n\t\tif raw :=')
            text = replace(text, '\t\tvar memory runtime.MemStats\n\t\truntime.ReadMemStats(&memory)',
                           '\t\tif stock != nil && action == "reset-without-gc" { stock.start(r.Context()) }\n'
                           '\t\tvar memory runtime.MemStats\n\t\truntime.ReadMemStats(&memory)')
            return replace(text, '\t\tsonic.ConfigStd.NewEncoder(w).Encode(result)',
                           '\t\tif stock != nil && action == "settle" {\n'
                           '\t\t\tif err := stock.settle(active.Load(), execution); err != nil { http.Error(w, err.Error(), http.StatusInternalServerError); return }\n'
                           '\t\t}\n\t\tsonic.ConfigStd.NewEncoder(w).Encode(result)')
        edit('server/conversion_http_performance_test.go', instrument_process)
        edit('server/gateway_route.go', lambda text: after_function(text, 'func (s *Server) prepareGatewayPlan(',
             'supplementStockRequest(ctx, path, body)'))
        edit('server/conversion_http_performance_test.go', lambda text: stock_wire_process(text, provider=False))
        edit('server/conversion_flamegraph_test.go', stock_wire_driver)
    def dispatch(text):
        entry = {'candidate': 'if candidate.continuation != nil {\n\t\tcandidate.continuation.sink = options.Diagnostics',
                 'dev173': 'prepared := plan.request', 'baseline': 'encoding, err := candidate.prepareRequestEncoding('}[arm]
        def forward(body):
            body = replace(body, entry, 'leaveDispatch := supplementCloseOnce(supplementStage(ctx, "conversion.request-dispatch"))\n\tdefer leaveDispatch()\n\t' + entry)
            body = replace(body, 'setRecordModel(record, candidate.model,', 'leaveDispatch()\n\tsetRecordModel(record, candidate.model,')
            return replace(body, 'body := wireValue.Bytes()', 'body := supplementRequestBytes(ctx, wireValue)')
        return in_function(text, 'func (s *Server) forwardGateway(', forward)
    edit('server/gateway_protocol.go', dispatch)
    edit('server/http_response.go', lambda text: replace(replace(text, 'type responseStream struct {',
         'type responseStream struct {\n\tsupplementProbe *supplementProbe'), 'n, err := w.ExtWriter.Write(p)',
         'n, err := w.ExtWriter.Write(p)\n\tsupplementAcceptedBytes(w.supplementProbe, n)'))
    if physical:
        physical_sites(arm, edit)
    check_selected_symbols(source / 'backend', {Path(path): Path(replacement).read_text(encoding='utf-8') for path, replacement in replacements.items()})
    manifest = list(manifest.values())
    write(output / 'inputs.json', manifest)
    write(output / 'overlay.json', {'Replace': replacements})
    return output / 'overlay.json', manifest


def physical_sites(arm, edit):
    legacy = arm != 'candidate'
    def clone_calls(text, count):
        text = replace(text, 'strings.Clone(', 'supplementCloneBytes(', count)
        if not re.search(r'\bstrings\.[A-Z]\w*\(', text):
            declaration = 'import "strings"\n' if 'import "strings"\n' in text else '\t"strings"\n'
            text = replace(text, declaration, '')
        return text

    def scanner(text, signature, site, edits):
        return in_function(text, signature, lambda body:
            f'\n\tsupplementReads := 0\n\tdefer func() {{ noteSupplementTraffic("{site}", supplementReads) }}()' + edits(body))

    def scanned(text, signature, site, anchor, increment='++'):
        indent = re.match(r'\t+', anchor)[0]
        return scanner(text, signature, site, lambda body: replace(body, anchor, f'{indent}supplementReads{increment}\n' + anchor))

    edit('protocol/value.go', lambda text: scanned(clone_calls(text, 1), 'func plainJSONString(',
         'value.plain-string-byte-reads', '\t\tcharacter := value[index]'))
    edit('protocol/value.go', lambda text: replace(text, 'return Value{raw: `"` + value + `"`}',
         'owned := `"` + value + `"`\n\t\tnoteSupplementTraffic("value.plain-string-payload-copy", len(value))\n'
         '\t\tnoteSupplementTraffic("value.plain-string-framing-writes", 2)\n\t\treturn Value{raw: owned}'))
    edit('protocol/value_reader.go', lambda text: clone_calls(text, 6))
    edit('protocol/value_container.go', lambda text: clone_calls(text, 1))
    parse = 'func ParseValue(raw []byte) (Value, error) {\n\tif !jsonutil.Valid(raw) {\n\t\treturn Value{}, fmt.Errorf("invalid JSON value")\n\t}\n\treturn Value{raw: string(raw)}, nil\n}'
    edit('protocol/value.go', lambda text: replace(text, parse,
        'func ParseValue(raw []byte) (Value, error) {\n\tnoteSupplementTraffic("parse.opaque-input", len(raw))\n'
        + ('\tlegacySupplementParse(len(raw))\n' if legacy else '')
        + '\tif !jsonutil.Valid(raw) {\n\t\treturn Value{}, fmt.Errorf("invalid JSON value")\n\t}\n'
        + '\tvalue := Value{raw: string(raw)}\n\tnoteSupplementTraffic("parse.owned-copy", value.Len())\n'
        + ('\tlegacySupplementParseCopy(value.Len())\n' if legacy else '') + '\treturn value, nil\n}'))
    edit('protocol/value.go', lambda text: replace(text, 'func (value Value) Bytes() []byte { return []byte(value.raw) }',
         'func (value Value) Bytes() []byte {\n\towned := []byte(value.raw)\n\tnoteSupplementTraffic("value.bytes-copy", len(owned))\n\treturn owned\n}'))
    edit('protocol/json_output.go', lambda text: replace(text, 'builder.WriteString(parts.readPart(index))',
         'written, _ := builder.WriteString(parts.readPart(index))\n\t\tnoteSupplementTraffic("output.part-copy", written)'
         + ('\n\t\tlegacySupplementCopy(ctx, written)' if legacy else '')))
    edit('protocol/json_output.go', lambda text: replace(text, 'if left[:length] != right[:length] {',
         'noteSupplementTraffic("layout.equality-opaque-input", 2*length)\n\t\tif left[:length] != right[:length] {'))
    edit('protocol/value_encode.go', lambda text: replace(text, 'output.WriteString(part)',
         'supplementWriteString(&output, part, "container.part-copy")'))
    for piece in ('key', 'encoded'):
        edit('protocol/value_encode.go', lambda text: replace(text, f'output.WriteString({piece})',
             f'supplementWriteString(&output, {piece}, "container.key-copy")'))

    def meter(text):
        for signature, site, anchor in [('func (meter *typedMeter) scanRaw(', 'meter.raw-discriminants', '\t\tswitch raw[offset] {'),
                                        ('func plainMeterString(', 'meter.ascii-byte-reads', '\t\tc := text[i]'),
                                        ('func jsonStringBytes(', 'meter.string-byte-reads', '\t\tcharacter := value[offset]')]:
            text = scanned(text, signature, site, anchor)
        return text
    edit('protocol/typed_limits.go', meter)
    token_meter = 'scan' if legacy else 'scanObserved'
    edit('protocol/native.go', lambda text: scanned(text, f'func (meter *valueTokenMeter) {token_meter}(',
         'token-meter.byte-reads', '\t\ttoken := raw[offset]'))

    def spans(text):
        def spaces(body):
            return replace(body, 'for offset < len(raw) && strings.ContainsRune(" \\t\\r\\n", rune(raw[offset])) {\n\t\toffset++',
                           'for offset < len(raw) {\n\t\tsupplementReads++\n\t\tif !strings.ContainsRune(" \\t\\r\\n", rune(raw[offset])) { break }\n\t\toffset++')

        def strings_body(body):
            body = replace(body, 'next := strings.IndexByte(raw[offset:], \'"\')',
                           'noteSupplementTraffic("span.index-byte-opaque-input", len(raw)-offset)\n\t\tnext := strings.IndexByte(raw[offset:], \'"\')')
            return replace(body, "for back > start && raw[back] == '\\\\' {\n\t\t\tback--\n\t\t}",
                           "for back > start {\n\t\t\tsupplementReads++\n\t\t\tif raw[back] != '\\\\' { break }\n\t\t\tback--\n\t\t}")

        def values(body):
            body = replace(body, 'if raw[start] == \'"\' {', 'supplementReads++\n\tif raw[start] == \'"\' {')
            body = replace(body, "if raw[start] != '{' && raw[start] != '[' {",
                           "if raw[start] != '{' && func() bool { supplementReads++; return raw[start] != '[' }() {")
            body = replace(body, 'offset := start + 1\n\t\tfor offset < len(raw) && !strings.ContainsRune(" \\t\\r\\n,]}", rune(raw[offset])) {\n\t\t\toffset++',
                           'offset := start + 1\n\t\tfor offset < len(raw) {\n\t\t\tsupplementReads++\n\t\t\tif strings.ContainsRune(" \\t\\r\\n,]}", rune(raw[offset])) { break }\n\t\t\toffset++')
            return replace(body, '\t\tswitch raw[offset] {', '\t\tsupplementReads++\n\t\tswitch raw[offset] {')

        text = scanner(text, 'func skipJSONSpace(', 'span.whitespace-byte-reads', spaces)
        text = scanner(text, 'func jsonStringEnd(', 'span.backslash-byte-reads', strings_body)
        return scanner(text, 'func jsonValueEnd(', 'span.value-byte-reads', values)
    edit('protocol/value_container.go', spans)
    edit('protocol/expression_value.go', lambda text: clone_calls(text, 1))
    edit('protocol/value_pointer.go', lambda text: replace(
         after_function(text, 'func sonicObjectMember(', 'noteSupplementTraffic("pointer.sonic-object-opaque-input", value.Len())'),
         'searcher := ast.NewSearcher(value.raw)', 'noteSupplementTraffic("pointer.sonic-index-opaque-input", value.Len())\n\t\tsearcher := ast.NewSearcher(value.raw)'))
    index_entry = 'func (index *valueIndex) indexLargeSpans(' if legacy else 'func (index *valueIndex) indexLargeSpansObserved('
    edit('protocol/value_index.go', lambda text: scanned(text, index_entry,
         'index.token-byte-reads', '\t\tswitch raw[offset] {'))
    edit('protocol/plan_data_uri.go', lambda text: replace(text, 'metadata, payload, hasSeparator := strings.Cut(content, ",")',
         'noteSupplementTraffic("data-uri.separator-opaque-input", len(content))\n\tmetadata, payload, hasSeparator := strings.Cut(content, ",")'))
    edit('protocol/plan_text_compare.go', lambda text: in_function(text, 'func equalTextParts(', lambda body:
         replace(body, 'if first[:length] != second[:length] {',
                 'noteSupplementTraffic("text.equality-opaque-input", 2*length)\n\t\tif first[:length] != second[:length] {')))
    edit('protocol/plan_numeric.go', lambda text: scanned(text, 'func isIntegralNumber(',
         'numeric.mantissa-byte-reads', '\t\tdigit := mantissa[position]'))
    edit('protocol/plan_numeric.go', lambda text: in_function(text, 'func isIntegralNumber(', lambda body:
         replace(body, 'if position := strings.IndexAny(raw, "eE"); position >= 0 {',
                 'noteSupplementTraffic("numeric.exponent-search-opaque-input", len(raw))\n\tif position := strings.IndexAny(raw, "eE"); position >= 0 {')))
    edit('protocol/plan_numeric.go', lambda text: scanned(text, 'func readBoundedExponent(',
         'numeric.exponent-digit-reads', "\t\tdigit := int(raw[position] - '0')"))
    edit('protocol/stream_array_tracker.go', lambda text: in_function(text, 'func (hasher *streamValueHasher) writeString(', lambda body:
         replace(body, 'count := copy(hasher.scratch[:], text)',
                 'count := copy(hasher.scratch[:], text)\n\t\tnoteSupplementTraffic("digest.scratch-copy", count)\n\t\tnoteSupplementTraffic("digest.hash-opaque-input", count)')))
    edit('protocol/native_reconcile.go', lambda text: in_function(text, 'func equalNativeValues(', lambda body:
         replace(body, 'if left.raw == right.raw {',
                 'noteSupplementTraffic("native.literal-compare-opaque-input", left.Len()+right.Len())\n\tif left.raw == right.raw {')))

    if not legacy:
        edit('protocol/json_output.go', lambda text: scanned(text, 'func (cursor *compactDocumentCursor) next(',
             'layout.embedded-byte-reads', '\t\tresult := cursor.raw[0]'))
        edit('protocol/wire_forward.go', lambda text: scanned(text, 'func (parts *jsonOutputParts) checkSpan(',
             'wire.forward-token-byte-reads', '\t\ttoken := raw[offset]'))
        edit('protocol/wire_forward.go', lambda text: after_function(text, 'func (compiled *Compiled) validateWrittenWire(',
             'noteSupplementTraffic("wire.output-contract-invocations", 1)'))
        edit('protocol/wire_forward.go', lambda text: in_function(text, 'func (check *wireForwardCheck) value(', lambda body:
             replace(body, 'if !utf8.ValidString(raw) {',
                     'noteSupplementTraffic("wire.forward-utf8-opaque-input", len(raw))\n\tif !utf8.ValidString(raw) {')))
        def wire_paths(body):
            for call in ('return compiled.validateSelectedWireContract(', 'return compiled.validateWireInputView('):
                body = replace(body, call, 'noteSupplementTraffic("wire.residual-branches", 1)\n\t\t' + call)
            return replace(body, 'noteWireRegion(ctx, direction, EngineRegionCounts{ForwardProofs: 1})',
                           'noteWireRegion(ctx, direction, EngineRegionCounts{ForwardProofs: 1})\n\tnoteSupplementTraffic("wire.forward-proofs", 1)')
        edit('protocol/wire_forward.go', lambda text: in_function(text, 'func (compiled *Compiled) validateWrittenWire(', wire_paths))
        edit('protocol/wire_schema_plan.go', lambda text: after_function(text, 'func (plan *wireSchemaPlan) acceptsValue(',
             'noteSupplementTraffic("wire.schema-value-visits", 1)'))
        edit('protocol/wire_schema_plan.go', lambda text: in_function(text, 'func (plan *wireSchemaPlan) acceptsValue(', lambda body:
             replace(body, 'reader.opaque(len(raw))', 'reader.opaque(len(raw))\n\t\tnoteSupplementTraffic("wire.numeric-validator-opaque-input", len(raw))', 2)))
        edit('protocol/evaluation.go', lambda text: clone_calls(text, 1))
        def receipt_scan(text):
            def scan_body(body):
                for anchor in ('\t\ttoken := raw[offset]', '\t\t\t\tcharacter := raw[offset]', '\t\t\t\tif isDocumentScalarEnd(raw[offset]) {'):
                    indent = re.match(r'\t+', anchor)[0]
                    body = replace(body, anchor, indent + 'supplementReads++\n' + anchor)
                return replace(body, 'runeValue, size := utf8.DecodeRuneInString(raw[offset-1:])',
                               'runeValue, size := utf8.DecodeRuneInString(raw[offset-1:])\n\t\t\t\t\t\tnoteSupplementTraffic("normalize.receipt-rune-decoder-calls", 1)')
            return scanner(text, 'func scanDocumentLeafWithin(', 'normalize.receipt-byte-reads', scan_body)
        edit('protocol/document_leaf.go', receipt_scan)
        def compact(text):
            text = replace(text, '\t\tvisited++\n\t\tswitch raw[offset] {',
                           '\t\tsupplementReads++\n\t\tvisited++\n\t\tswitch raw[offset] {', 2)
            text = replace(text, 'output.WriteString(raw[start:offset])', 'supplementWriteString(&output, raw[start:offset], "normalize.compact-copy")')
            return replace(text, 'output.WriteString(raw[start:])', 'supplementWriteString(&output, raw[start:], "normalize.compact-copy")')
        edit('protocol/value_encode.go', lambda text: scanner(text, 'func compactObservedWireSpan(', 'normalize.compact-byte-reads', compact))
        def observed_spans(text):
            text = replace(text, 'visited := 0\n\tdefer func() { trace.noteScan(region, visited) }()',
                           'visited := 0\n\tdefer func() { trace.noteScan(region, visited); noteSupplementTraffic("span.backslash-byte-reads", visited) }()')
            text = replace(text, 'visited := 1\n\tdefer func() { trace.noteScan(region, visited) }()',
                           'visited := 1\n\tdefer func() { trace.noteScan(region, visited); noteSupplementTraffic("span.value-byte-reads", visited) }()')
            text = replace(text, 'next := strings.IndexByte(raw[offset:], \'"\')\n\t\tif next < 0 {\n\t\t\tvisited += len(raw) - offset\n\t\t\treturn len(raw)\n\t\t}\n\t\tvisited += next + 1',
                           'trace.noteOpaque(region, len(raw)-offset)\n\t\tnoteSupplementTraffic("span.index-byte-opaque-input", len(raw)-offset)\n'
                           '\t\tnext := strings.IndexByte(raw[offset:], \'"\')\n\t\tif next < 0 {\n\t\t\treturn len(raw)\n\t\t}')
            text = replace(text, 'index := strings.IndexByte(raw, candidate)\n\t\tif index >= 0 {\n\t\t\ttrace.noteScan(region, index+1)\n\t\t\treturn false\n\t\t}\n\t\ttrace.noteScan(region, len(raw))',
                           'trace.noteOpaque(region, len(raw))\n\t\tnoteSupplementTraffic("normalize.index-byte-opaque-input", len(raw))\n\t\tif strings.IndexByte(raw, candidate) >= 0 {\n\t\t\treturn false\n\t\t}')
            return scanned(text, 'func observedWirePrefix(', 'layout.prefix-operand-pair-reads', '\t\tif raw[index] != prefix[index] {', ' += 2')
        edit('protocol/physical_observation.go', observed_spans)
    else:
        edit('protocol/semantic_document.go', lambda text: scanned(text, 'func needsSemanticCompaction(',
             'normalize.compact-byte-reads', '\t\tswitch raw[offset] {'))
        edit('protocol/value_encode.go', lambda text: replace(text, 'encoded, _ := sonic.ConfigStd.MarshalToString(Value{raw: raw})',
             'noteSupplementTraffic("normalize.codec-opaque-input", len(raw))\n\tencoded, _ := sonic.ConfigStd.MarshalToString(Value{raw: raw})'))


def verify_overlay(source, path, manifest):
    mapping = read(path)['Replace']
    require(len(mapping) == len(manifest), 'overlay inventory length changed')
    for entry in manifest:
        original = source / 'backend' / entry['path']
        replacement = path.parent / entry['path'].replace('/', '__')
        require(mapping.get(str(original)) == str(replacement) and sha(replacement) == entry['overlaySHA256'],
                f'overlay substitution changed: {entry["path"]}')
        require(sha(original) == entry['originalSHA256'] if entry['originalSHA256'] else not original.exists(),
                f'overlay input changed: {entry["path"]}')


def measurement_coverage(arm, source, inputs):
    common = {
        'server/gateway_stream.go': ('buffered at frame/marker writer success', 'flushed at production Flush success', 'committed after validation and continuation commits'),
        'server/http_response.go': ('failed flush at the underlying ExtWriter; production error is sticky through finalize',),
        'server/gateway_session.go': ('actual two-peer payload comparison, not TCP acknowledgement',),
        'server/usage_writer.go': ('exact asynchronous usage batch identity, observed after persistence and batch release',),
    }
    covered = {
        'protocol/semantic_document.go': ('compact predicate explicit raw discriminants', 'library searches are not byte-scan counters'),
        'protocol/json_output.go': ('explicit output-part append bytes only',),
        'protocol/typed_limits.go': ('typed raw discriminants and byte checks in Go string loops',),
        'protocol/plan_output.go': ('old plan node dispatches, not VM instructions',),
    } if arm == 'baseline' else {
        'protocol/value.go': ('ParseObservedValue opaque input bytes and owned output bytes',),
        'protocol/physical_observation.go': ('explicit JSON boundary, whitespace, escape and prefix scan iterations', 'opaque library input and borrowed ranges are separate'),
        'protocol/vm_runtime.go': ('emitted bytecode and executed standalone entry inventory',),
        'protocol/document_leaf.go': ('actual reads in entry, deep merge and order leaf receipts; no copy inferred from compact length',),
        'protocol/wire_forward.go': ('forwarded span token reads, validation invocations and fallback/proof path',),
        'protocol/transport_http.go': ('low-level write attempts/returned bytes and buffered frame payload',),
        'protocol/session_transport.go': ('per-direction successful WS Write and callback boundary',),
        'protocol/evaluation.go': ('opt-in VM instruction visits by region',),
    }
    common |= {
        'protocol/value_reader.go': ('successful string detach payload copies',),
        'protocol/value_encode.go': ('output key and part copies', 'explicit candidate compaction reads and writes including transient and losing region work'),
        'protocol/value_container.go': ('explicit JSON value and backslash byte reads', 'IndexByte argument bytes are opaque input, not physical reads'),
        'protocol/typed_limits.go': ('typed raw discriminants and byte checks in Go string loops, including failing branches',),
        'protocol/native.go': ('raw resource token meter loop byte inspections',),
        'protocol/expression_value.go': ('actual owned string copies; borrowed parse operands are not copies',),
        'protocol/value_pointer.go': ('Sonic object and index operand bounds, not counted as scans',),
        'protocol/value_index.go': ('explicit index-build token reads',),
        'protocol/plan_data_uri.go': ('opaque separator search argument bounds',),
        'protocol/plan_numeric.go': ('explicit mantissa/exponent bytes plus opaque searchable argument bounds',),
        'protocol/plan_text_compare.go': ('opaque equality operand bounds',),
        'protocol/stream_array_tracker.go': ('digest scratch copies and opaque hash input bounds',),
        'protocol/native_reconcile.go': ('opaque native comparison operand bounds',),
        'protocol/json_output.go': ('successful explicit builder part writes, including abandoned partial output',),
        'protocol/value.go': ('successful Value.Bytes and ParseValue owned result copies', 'ASCII reads, compact codec-result detach and plain payload copy', 'JSON validation input is opaque'),
    }
    hashes = {row['path']: row['overlaySHA256'] for row in inputs}
    return {file: {'sourceSHA256': sha(source / 'backend' / file), 'overlaySHA256': hashes.get(file), 'observes': units}
            for file, units in (covered | common).items()}


def fixtures(tool, baseline, output):
    require(sha(tool) == FIXTURE_TOOL and sha(tool.with_suffix('.json')) == FIXTURE_SPEC, 'wrong immutable input recipe')
    generator = load('fixtures', tool)
    files = generator.fixture_files()
    phases = {case['id']: case['phase'] for case in read(tool.with_suffix('.json'))['scenarios']}
    cases = list(phases)
    require(set(cases) == {str(Path(name).parent).replace('\\', '/') for name in files if name.endswith('/request.json')}, 'supplement inventory drift')
    files['ordinary-stream-v1/request.json'] = files['failing-stream-write-v1/request.json']
    files['ordinary-stream-v1/provider.sse'] = files['failing-stream-write-v1/provider.sse']
    files['failed-third-flush-v1/request.json'] = files['ordinary-stream-v1/request.json']
    files['failed-third-flush-v1/provider.sse'] = files['ordinary-stream-v1/provider.sse']
    files['ndjson-stream-v1/request.json'] = files['ordinary-stream-v1/request.json']
    files['ndjson-stream-v1/provider.sse'] = files['ordinary-stream-v1/provider.sse']
    files['malformed-after-flush-v1/request.json'] = files['ordinary-stream-v1/request.json']
    prefix = files['ordinary-stream-v1/provider.sse'].split(b'\n\n', 2)
    require(len(prefix) == 3 and all(chunk.startswith(b'data: {') for chunk in prefix[:2]), 'late stream fixture lost its valid prefix')
    files['malformed-after-flush-v1/provider.sse'] = b'\n\n'.join(prefix[:2]) + b'\n\ndata: {"incomplete":\n\n'
    duplicate = rb'{"model":"shadow","\u006dodel":"grp","max_tokens":128,"messages":[{"role":"user","content":"<\u2028\ud83d\udc38"}],"vendor":{"a":-0,"\u0061":1e3}}'
    simple = generator.chat([generator.message('boundary')])
    files['escaped-duplicates-v1/request.json'] = duplicate
    files['history256k-self-attribution-v1/request.json'] = files['history256k-cross-v1/request.json']
    files['common/chat-response.json'] = b'{"id":"response","object":"chat.completion","created":1,"model":"upstream","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105}}'
    files['invalid-utf8-v1/request.json'] = simple.replace(b'boundary', b'\xff-boundary')
    files['body-limit-exact-v1/request.json'] = simple.ljust(1024, b' ')
    files['body-limit-plus-one-v1/request.json'] = simple.ljust(1025, b' ')
    files['body-limit-malformed-tail-v1/request.json'] = simple.ljust(1024, b' ') + b'{'
    cases += ['ordinary-stream-v1', 'ndjson-stream-v1', 'malformed-after-flush-v1', 'failed-third-flush-v1', 'escaped-duplicates-v1', 'invalid-utf8-v1', 'body-limit-exact-v1', 'body-limit-plus-one-v1',
              'body-limit-malformed-tail-v1', 'history256k-self-attribution-v1']
    for case in cases:
        phases.setdefault(case, 'correctness-only' if case in {'malformed-after-flush-v1', 'failed-third-flush-v1', 'invalid-utf8-v1',
                                                               'body-limit-plus-one-v1', 'body-limit-malformed-tail-v1'} else 'supplemental-diagnostic')
    alpha, beta = [baseline / f'backend/protocol/testdata/sessions/session-{side}/mapping.json' for side in ('alpha', 'beta')]
    client, provider = [read(path)['sessionSamples'][0]['steps'] for path in (alpha, beta)]
    require(len(client) == len(provider) == 16, 'pinned old socket fixture changed')
    steps = []
    for left, right in zip(client, provider, strict=True):
        require(left['direction'] == right['direction'] and left['direction'] in ('decode_event', 'decode_client_event'), 'old socket fixture direction changed')
        if left['direction'] == 'decode_event':
            steps.append({'Origin': 'provider', 'Payload': right['input']})
        else:
            payload = left['input']
            if payload.get('event') == 'session.configure':
                payload['settings']['model'] = 'group'
            steps.append({'Origin': 'client', 'Payload': payload})
    files['ws-cross-session-v1/steps.json'] = generator.wire(steps)
    for name, data in files.items():
        path = output / name
        path.parent.mkdir(parents=True, exist_ok=True)
        with path.open('xb') as target:
            target.write(data)
    manifest = {name: {'bytes': len(data), 'sha256': sha(output / name)} for name, data in sorted(files.items())}
    write(output.parent / 'fixtures.json', {'generatorSHA256': FIXTURE_TOOL, 'recipeSHA256': FIXTURE_SPEC, 'orderedHTTPCases': cases, 'httpPhases': phases,
          'socketCase': 'ws-cross-session-v1', 'socketInputSources': {str(path.relative_to(baseline)): sha(path) for path in (alpha, beta)}, 'files': manifest})
    return phases, manifest


def verified_policy_rekeys(proof):
    name = 'TestFusedCorpusPolicyIdentityProvenance'
    log = proof.read_text(encoding='utf-8-sig')
    require(len(re.findall(r'^--- PASS: ' + name + r' \(', log, re.MULTILINE)) == 1, 'independent old/new policy identity comparison is missing')
    source = (ROOT / 'backend/protocol/builtin/conversion_corpus_dsl3_test.go').read_text(encoding='utf-8')
    table = re.findall(r'\{"([0-9a-f]{64})", "([0-9a-f]{64})"\}: \{"([0-9a-f]{64})", "([0-9a-f]{64})"\}', source)
    old_to_new = {(old_hash, old_revision): (new_hash, new_revision) for old_hash, old_revision, new_hash, new_revision in table}
    require(table and len(table) == len(old_to_new), 'invalid independently checked policy identity table')
    return old_to_new


def builtin_http_fixtures(baseline, path):
    def wire(value):
        return json.dumps(value, ensure_ascii=False, separators=(',', ':'))

    inputs, provider, identities = {}, {}, {}
    for name, (identity, generate, stream) in BUILTINS.items():
        root = baseline / 'backend/protocol/builtin/packages' / name
        spec, mapping = root / 'spec.json', root / 'mapping.json'
        identities.update({str(item.relative_to(baseline)).replace('\\', '/'): sha(item) for item in (spec, mapping)})
        pinned = read(spec)
        operations = pinned['operations']
        require(pinned['id'] == identity and all(operations[kind]['path'] == route and operations[kind]['method'] == 'POST'
                and operations[kind]['transport'] == transport for kind, route, transport in
                [('generate', generate, 'http_json'), ('stream', stream, 'sse')]), f'{name}: builtin HTTP operation inventory drift')
        samples = read(mapping)['samples']
        anchors = {}
        for sample_id, direction, shape in (('text-decode-response', 'decode_response', dict), ('declared-stream-native-decode', 'decode_event', list)):
            hits = [sample for sample in samples if sample['id'] == sample_id]
            require(len(hits) == 1 and hits[0]['direction'] == direction and isinstance(hits[0]['input'], shape) and hits[0]['input'],
                    f'{name}: expected one pinned nonempty {direction} sample {sample_id}')
            anchors[sample_id] = hits[0]['input']
        for kind in ('generate', 'stream'):
            is_stream = kind == 'stream'
            route = operations[kind]['path'].replace('{model}', 'grp')
            provider_uri = route + ('?alt=sse' if name == 'google-generate-content' and is_stream else '')
            chat = {'model': 'grp', 'messages': [{'role': 'user', 'content': 'hi'}], 'max_tokens': 32, 'stream': is_stream}
            request = ({**chat, **({'stream_options': {'include_usage': True}} if is_stream else {})} if name == 'openai-chat' else
                       chat if name == 'anthropic' else
                       {'model': 'grp', 'input': 'hi', 'max_output_tokens': 32, 'store': False, 'stream': is_stream} if name == 'openai-responses' else
                       {'contents': [{'role': 'user', 'parts': [{'text': 'hi'}]}], 'generationConfig': {'maxOutputTokens': 32}})
            inputs[name, kind] = ('/gateway/' + identity + provider_uri, route, wire(request))
            if not is_stream:
                value = deepcopy(anchors['text-decode-response'])
                value['modelVersion' if name == 'google-generate-content' else 'model'] = 'grp'
                provider[name, kind] = (provider_uri, wire(value), wire(value | {'extension': {'witness': 'native-response-only'}}))
                continue
            def frames(native):
                rows = deepcopy(anchors['declared-stream-native-decode'])
                for row in rows:
                    for value in (row, row.get('response', {}), row.get('message', {})):
                        for field in ('modelVersion', 'model'):
                            if field in value:
                                value[field] = 'grp'
                    if not native:
                        row.pop('extension', None)
                return ''.join((f'event: {row["type"]}\n' if name in ('anthropic', 'openai-responses') else '') +
                               'data: ' + wire(row) + '\n\n' for row in rows)
            provider[name, kind] = (provider_uri, frames(False), frames(True))
    fixtures = []
    for target, target_spec in BUILTINS.items():
        for source, source_spec in BUILTINS.items():
            for kind in ('generate', 'stream'):
                uri, path_only, body = inputs[source, kind]
                outbound, converted, native = provider[target, kind]
                diagnostic = target == source == 'openai-chat' and kind == 'generate'
                mock_return = native if source == target else converted
                if diagnostic:
                    missing_model = json.loads(mock_return)
                    del missing_model['model']
                    mock_return = wire(missing_model)
                fixtures.append({'Name': f'{target}/{source}/{kind}', 'Source': source, 'Target': target, 'SourceID': source_spec[0], 'TargetID': target_spec[0],
                                 'Kind': kind, 'IngressURI': uri, 'IngressPath': path_only, 'ProviderURI': outbound, 'Request': body,
                                 'MockReturn': mock_return, 'NativeResponse': source == target and kind == 'generate',
                                 'RequiredDiagnostic': 'chat-response-model' if diagnostic else ''})
    require(len(fixtures) == len({row['Name'] for row in fixtures}) == 32, 'incomplete ordered builtin HTTP matrix')
    write(path, fixtures)
    return fixtures, identities


def compare_builtin_http(fixtures, baseline, candidate, old_to_new):
    stock = load('stock_wire_validation', Path(__file__).with_name('dsl3-windows-stock.py'))

    def digest(text):
        raw = text.encode()
        return {'Bytes': len(raw), 'SHA256': hashlib.sha256(raw).hexdigest()}

    names = {row['Name'] for row in fixtures}
    for report in (baseline, candidate):
        require(type(report['PID']) is int and report['PID'] > 0 and set(report['Exchanges']) == names
                and set(report['Revisions']) == set(BUILTINS) and all(map(stock.hex_digest, report['Revisions'].values())),
                'missing builtin gateway exchanges or selected revision inventory')
    for fixture in fixtures:
        name = fixture['Name']
        stream = fixture['Kind'] == 'stream'
        pairs = []
        for report in (baseline, candidate):
            row = deepcopy(report['Exchanges'][name])
            gateway, client, provider = row['Gateway'], row['Client'], row['Provider']
            received, outbound, delivery = client['Request'], provider['Request'], client['Response']
            response = gateway['ProviderReturn']
            require(received['Method'] == gateway['Method'] == outbound['Method'] == 'POST' and received['URI'] == gateway['URI'] == fixture['IngressURI']
                    and received['Body'] == gateway['Received'] == digest(fixture['Request']) and gateway['Path'] == fixture['IngressPath']
                    and gateway['Ingress']['definitionId'] == fixture['SourceID'] and gateway['Target']['definitionId'] == fixture['TargetID']
                    and gateway['IngressRevision'] == report['Revisions'][fixture['Source']] and gateway['TargetRevision'] == report['Revisions'][fixture['Target']]
                    and gateway['Operation'] == BUILTINS[fixture['Target']][2 if stream else 1]
                    and gateway['Transport'] == ('sse' if stream else 'http_json') and outbound['URI'] == fixture['ProviderURI']
                    and outbound['Body'] == gateway['Sent'] and stock.payload_digest(outbound['Body']), f'{name}: actual admitted route or provider wire mismatch')
            require(stock.complete_provider_return(response, provider['Response'], outbound['URI'], stream)
                    and response['Entity']['Body'] == digest(fixture['MockReturn']) and (response['Trailers'] or {}) == ({'X-Fixture-End': ['complete']} if stream else {})
                    and delivery['Status'] == gateway['Status'] == 200 and delivery['Complete'] and stock.payload_digest(delivery['Entity']['Body'])
                    and (bool(delivery['Entity']['Frames']) is stream) and delivery['Entity']['PendingFrameBytes'] == 0
                    and not any((delivery['Trailers'] or {}).values()), f'{name}: actual provider return or delivered HTTP/SSE incomplete')
            writes = row['DeliveryWrites']
            require((writes['attempted'] == writes['buffered'] == writes['flushedWrites'] == len(delivery['Entity']['Frames'])
                     == writes['committed'] + writes['markers'] and writes['flushAttempts'] == writes['flushes']
                     == writes['commitGroups'] + writes['finishFlushes'] and writes['pending'] == 0
                     and writes['acceptedBytes'] == delivery['Entity']['Body']['Bytes']) if stream else not any(writes.values()),
                    f'{name}: committed frame/write/flush evidence does not match actual client bytes')
            require(row['NativeResponse'] is fixture['NativeResponse'], f'{name}: response-owned native evidence differs')
            if fixture['NativeResponse']:
                require(delivery['Entity']['Body'] not in (received['Body'], outbound['Body']),
                        f'{name}: native delivery replayed the ingress or the outbound request instead of a provider response')
            gateway.pop('IngressRevision')
            gateway.pop('TargetRevision')
            if report is baseline:
                for issue in row['Settlement']['Diagnostics'] or []:
                    key = (issue.get('policyHash'), issue.get('policyRevision'))
                    if key in old_to_new:
                        require(issue.get('evidence') == 'engine-default', f'{name}: policy identity rewrite outside independent proof')
                        issue['policyHash'], issue['policyRevision'] = old_to_new[key]
            pairs.append(row)
        require(pairs[0] == pairs[1], f'{name}: independent exact gateway legs, diagnostic order, outcome or settlement changed')


def comparable_settlements(case, receipt, count, old_to_new=None):
    rows = sorted(deepcopy(receipt['Settlements']), key=lambda row: row['RequestID'])
    require(len(rows) == count, f'{case}: missing settled request')
    for row in rows:
        if old_to_new:
            for issue in row['Diagnostics'] or []:
                key = (issue.get('policyHash'), issue.get('policyRevision'))
                if key in old_to_new:
                    require(issue.get('evidence') == 'engine-default', f'{case}: policy rekey cannot apply to authored or fallback diagnostics')
                    issue['policyHash'], issue['policyRevision'] = old_to_new[key]
        delivery = row['Delivery']
        if delivery:
            delivery.pop('error', None)
    return rows


def settlement_boundary(case, receipt, *, control=False):
    count = max(1, receipt['ProviderCalls'])
    boundary = receipt['SettlementBoundary']
    require(boundary == {'Requests': count, 'HTTPCompleted': count, 'AsyncWritten': count, 'WriterReleased': count,
                         'QueueDepth': 0, 'RetainedBytes': 0, 'Failures': 0, 'Synchronous': 0}
            and receipt['HeldAfterHTTPBeforeUsage'] is control
            and [row['RequestID'] for row in receipt['Settlements']] == [f'dsl3-supplement-{index:03d}' for index in range(1, count + 1)],
            f'{case}: missing exact HTTP completion and persisted asynchronous writer boundary')
    return boundary


def compare_transcript(case, expected, candidate, old_to_new=None, *, same_source=False):
    for key in ('Status', 'RequestSHA256', 'ClientSHA256', 'ClientBytes', 'ClientTrailers', 'ClientReadComplete', 'Trailer', 'ProviderCalls', 'ProviderSHA256', 'ErrorKind',
                'Delivery', 'AttemptedWrites', 'BufferedWrites', 'FlushAttempts', 'Flushes', 'FlushedWrites', 'FlushedMarkers', 'CommitGroups', 'CommittedFrames'):
        require(expected[key] == candidate[key], f'{case}: independent gateway result differs at {key}')
    count = settlement_boundary(case, expected)['Requests']
    require(settlement_boundary(case, candidate)['Requests'] == count, f'{case}: settled request count differs')
    require(comparable_settlements(case, expected, count, old_to_new) == comparable_settlements(case, candidate, count),
            f'{case}: ordered diagnostics, usage, or settlement differs from pinned gateway')
    require(len(candidate['IngressRevisions']) == len(expected['IngressRevisions']) > 0, f'{case}: no ingress pin witness')
    if same_source:
        require(candidate['IngressRevisions'] == expected['IngressRevisions'] and candidate['FirstIssue'] == expected['FirstIssue'],
                f'{case}: measurement mode changed pinned revisions or the first diagnostic')
        require(set(candidate['HTTPExchanges']) == {row['RequestID'] for row in candidate['Settlements']}
                and candidate['HTTPExchanges'] == expected['HTTPExchanges'],
                f'{case}: actual measured request/return/delivery bytes, ordered frames, closure or keyed HTTP settlement differs from the arm reference')


def require_selected(engine, directions, context):
    require(engine['kind'] == 'vm-observed-regions', f'{context}: missing candidate execution observation')
    for direction in directions:
        rows = engine['documentExpressions'].get(direction, [])
        require(sum(row['Instructions'] for row in rows) > 0 and all(row['LegacyNodes'] == 0 for row in rows),
                f'{context}: no VM instructions executed for {direction}')
        require(any(sum(row['Instructions'] for row in observations) > 0 for key, observations in engine['regions'].items()
                    if key.startswith(direction + '/')), f'{context}: no regional instructions for {direction}')
        require(any(region['Direction'] == direction and region['MappingInstructions'] > 0 and region['ExecutedEntries'] > 0
                    for tape in engine['emittedTapes'].get('standalone', []) for region in tape['Regions']),
                f'{context}: no emitted and executed standalone tape for {direction}')


def compare(case, expected, candidate, old_to_new):
    compare_transcript(case, expected, candidate, old_to_new)
    require(expected['Engine']['kind'] == 'old-interpreter-observed-boundaries' and candidate['Engine']['kind'] == 'vm-observed-regions',
            f'{case}: incorrect instrumentation arms')
    if candidate['ProviderCalls'] > 0:
        require(expected['Engine']['planDispatches'] > 0, f'{case}: no old interpreter execution counters')
        require_selected(candidate['Engine'], ('decode_request', 'encode_request'), case)
        if case in {'ordinary-stream-v1', 'ndjson-stream-v1', 'failed-third-flush-v1'}:
            require_selected(candidate['Engine'], ('decode_event', 'encode_event'), case)
        elif case not in {'failing-stream-write-v1', 'blocked-stream-write-v1', 'malformed-after-flush-v1'} and 'stream-write-v1' not in case:
            require_selected(candidate['Engine'], ('decode_response', 'encode_response'), case)
        parses = candidate['Engine']['regions'].get('decode_request/parse', [])
        require(sum(row['OpaqueCalls'] for row in parses) >= candidate['ProviderCalls'] and sum(row['CopiesObserved'] for row in parses) >= candidate['ProviderCalls'],
                f'{case}: no actual request JSON admission and ownership-copy witness')
    if case in {'ordinary-stream-v1', 'ndjson-stream-v1', 'failed-third-flush-v1'}:
        for row in (expected, candidate):
            if case == 'failed-third-flush-v1':
                require(row['AttemptedWrites'] == row['BufferedWrites'] == row['FlushAttempts'] == 3
                        and row['CommittedFrames'] == row['CommitGroups'] == row['Flushes'] == row['FlushedWrites'] == 2 and row['FlushedMarkers'] == 0,
                        f'{case}: third buffered write counted as flushed or committed')
                require(row['Settlements'][0]['Delivery']['phase'] == 'response_flush' and row['Delivery'] == 'failed',
                        f'{case}: settlement did not record the failed underlying flush')
            else:
                require(row['BufferedWrites'] == row['FlushedWrites'] == row['Flushes'] == row['FlushAttempts'] > 2 and
                        row['CommittedFrames'] == row['CommitGroups'] == row['FlushedWrites'] - row['FlushedMarkers'],
                        f'{case}: ordinary buffered/flush/commit boundaries disagree')
        transport = candidate['Engine']['regions'].get('encode_event/transport', [])
        require(sum(row['FlushAttempts'] for row in transport) == candidate['FlushAttempts']
                and sum(row['FlushesAcknowledged'] for row in transport) == candidate['Flushes']
                and sum(row['FramesBuffered'] for row in transport) == candidate['BufferedWrites'] - candidate['FlushedMarkers']
                and sum(row['FramesFlushed'] for row in transport) == candidate['FlushedWrites'] - candidate['FlushedMarkers']
                and sum(row['FramesCommitted'] for row in transport) == candidate['CommittedFrames']
                and sum(row['WrittenBytes'] for row in transport) > 0, f'{case}: writer and flush accounting did not reach the live path')


def observed_delivery(observed):
    return {'writeAttempts': observed['AttemptedWrites'], 'bufferedWrites': observed['BufferedWrites'],
            'flushAttempts': observed['FlushAttempts'], 'successfulFlushes': observed['Flushes'], 'flushedWrites': observed['FlushedWrites'],
            'flushedTransportMarkers': observed['FlushedMarkers'], 'commitGroups': observed['CommitGroups'],
            'committedFrames': observed['CommittedFrames'], 'bytesAcceptedByWriterBeforeFlushOutcome': observed['AcceptedWriteBytes'],
            'clientPayloadSHA256': observed['ClientSHA256'], 'clientPayloadBytes': observed['ClientBytes'],
            'clientTrailers': observed['ClientTrailers'], 'clientReadComplete': observed['ClientReadComplete']}


def measured(case, observed, stages, process):
    require(process['PeakWorking'] > 0 and process['PeakHeap'] > 0 and process['GoAllocations'] > 0 and process['GoAllocatedBytes'] > 0,
            f'{case}: process working set, heap or allocation window unavailable')
    require(not process['StageCPU'] and not process['Engine'] and not process['Traffic'] and not process['Retained'] and process['GoForcedGC'] == 0
            and not stages['Engine'] and not stages['Traffic'] and not stages['MeasuredProcessCPU'] and not observed['StageCPU'] and not observed['MeasuredProcessCPU'],
            f'{case}: supplemental timing or live-heap intervals overlapped instrumentation')
    pids = {field: process[field] for field in ('GatewayPID', 'ProviderPID', 'ClientPID')}
    require(min(pids.values()) > 0 and len(set(pids.values())) == 3, f'{case}: process measurements include in-process driver or mock')
    required_stages = ['request.prepare-including-routing']
    if observed['ProviderCalls']:
        required_stages += ['conversion.request', 'request.parse', 'decode_request.mapping', 'encode_request.mapping', 'request.final-wire']
        if any(tag in case for tag in ('stream-v1', 'stream-write-v1', 'flush-v1', 'malformed-after-flush-v1')):
            required_stages += ['conversion.stream-source', 'conversion.stream-output', 'stream.parse', 'decode_event.mapping', 'encode_event.mapping', 'stream.final-wire']
        else:
            required_stages += ['response.convert', 'response.parse', 'decode_response.mapping', 'encode_response.mapping', 'conversion.response-delivery-copy']
    elif case.startswith('body-limit-') and observed['Status'] == 413:
        required_stages = []
    elif case == 'malformed-tail-v1':
        required_stages += ['conversion.request', 'request.parse']
    if case == 'concurrent-activation-v1':
        required_stages += ['outside.activation-publish']
    boundary = settlement_boundary(case, process)
    completed = boundary['WriterReleased']
    stage_metrics = measured_stages(case, stages['StageCPU'], required_stages, completed)
    traffic = physical_report(case, observed['Traffic'], ['request.parse'] if observed['ProviderCalls'] else [])
    return {
        'process': {'pids': pids, 'settlementBoundary': boundary,
                    'userKernelNsPerSettledRequest': process['MeasuredProcessCPU'] / completed if process['MeasuredProcessCPU'] else 'unmeasured',
                    'settledRequests': completed, 'allocationsPerSettledRequest': process['GoAllocations'] / completed,
                    'allocatedBytesPerSettledRequest': process['GoAllocatedBytes'] / completed,
                    'gcCycles': process['GoGC'], 'forcedGCCycles': process['GoForcedGC'], 'gcPauseNs': process['GoGCPauseNs'],
                    'peakWorkingSetBytes': process['PeakWorking'], 'peakHeapBytes': process['PeakHeap']},
        'stages': stage_metrics,
        'completeConversionStageCpu': 'unmeasured', 'completeScanCopyTotals': 'unmeasured', 'fullyAttributedCompiledLiveHeap': 'unmeasured',
        'engineBoundaries': observed['Engine'], 'symmetricPhysicalSites': traffic,
        'delivery': observed_delivery(observed),
    }


def measured_stages(case, stages, required, completed, *, unit='Settlement'):
    require(stages.get('calibration.empty-scope', {}).get('Calls') == 32, f'{case}: missing timer calibration')
    for name in required:
        require(stages.get(name, {}).get('Calls', 0) > 0, f'{case}: required CPU stage not entered: {name}')
    output = {}
    conversion_ticks, timed_conversion_calls, roots, roots_with_child = 0, 0, 0, 0
    conversion_threads = set()
    for name, row in stages.items():
        require(0 <= row['ExclusiveUserKernelNs'] <= row['UserKernelNs'] and 0 <= row['PositiveIntervals'] <= row['Calls'],
                f'{case}: invalid nested thread CPU observation {name}')
        require(sum(row['Threads'].values()) == row['Calls'], f'{case}: invalid stage/thread accounting {name}')
        conversion_only = row['ConversionCalls'] > 0
        require(0 <= row['RootIntervalsWithChildren'] <= row['ConversionRoots'] <= row['ConversionCalls'] <= row['Calls']
                and 0 <= row['ConversionExclusiveNs'] <= row['ExclusiveUserKernelNs'], f'{case}: impossible conversion ownership accounting {name}')
        if conversion_only:
            conversion_ticks += row['ConversionExclusiveNs']
            timed_conversion_calls += row['ConversionCalls']
            roots += row['ConversionRoots']
            roots_with_child += row['RootIntervalsWithChildren']
            conversion_threads.update(row['Threads'])
        output[name] = {'calls': row['Calls'], 'nonzeroIntervals': row['PositiveIntervals'], 'threads': row['Threads'],
                        'conversionOwnedCalls': row['ConversionCalls'], 'conversionRootIntervals': row['ConversionRoots'],
                        'rootIntervalsSpanningChildCalls': row['RootIntervalsWithChildren'],
                        'inclusiveUserKernelNs': row['UserKernelNs'] or 'unmeasured',
                        'exclusiveUserKernelNs': row['ExclusiveUserKernelNs'] if row['UserKernelNs'] else 'unmeasured'}
    if any(name.endswith('.mapping') for name in required):
        require(roots > 0 and roots_with_child > 0, f'{case}: missing continuous conversion-root interval')
    return {'boundaries': output, 'scopedConversionThreadUserKernelNs': conversion_ticks or 'unmeasured',
            f'scopedConversionThreadUserKernelNsPer{unit}': conversion_ticks / completed if conversion_ticks else 'unmeasured',
            'scopedConversionCalls': timed_conversion_calls, 'conversionOwnerThreadsObserved': len(conversion_threads),
            'conversionRootIntervals': roots, 'conversionRootsSpanningChildCalls': roots_with_child,
            'scope': 'continuous conversion-owned thread intervals include CPU between nested entry points, with cold compile, routing callbacks and transport subtracted; request, response, event projection/replay, output validation and session coordinator plus conversion-owned delivery callbacks',
            'excludes': 'unpropagated library/runtime workers, background GC, pinning effects, and any conversion outside the audited roots; no timer overhead subtraction; not gateway PID CPU'}


def measured_socket_stages(case, timed):
    require(not timed['Engine'] and not timed['Traffic'], 'socket timing overlapped physical counters')
    cpu = timed['StageCPU']
    require(cpu['session.translate-including-host']['Calls'] == 16
            and cpu['session.transport.write.client']['Calls'] == 10
            and cpu['session.transport.write.provider']['Calls'] == 6
            and cpu['session.transport.read.client']['Calls'] >= 6
            and cpu['session.transport.read.provider']['Calls'] >= 10,
            'socket coordinator and IO goroutines must execute the actual 16-message exchange')
    required = [name + '.mapping' for name in ('decode_event', 'encode_event', 'decode_client_event', 'encode_upstream_event')]
    required += ['session.translate-including-host', 'session.parse'] + [
        f'session.transport.{action}.{side}' for action in ('read', 'write') for side in ('client', 'provider')]
    return measured_stages(case, cpu, required, 1, unit='Session')


def physical_report(case, traffic, parse_stages):
    counters = traffic or {}
    for stage in parse_stages:
        opaque = counters.get(stage + '/parse.opaque-input', {})
        owned = counters.get(stage + '/parse.owned-copy', {})
        require(opaque.get('Calls', 0) == owned.get('Calls', 0) > 0 and opaque['Units'] == owned['Units'] > 0,
                f'{case}: missing successful validation/copy boundary for {stage}')
    conversion = {key: row for key, row in counters.items() if not key.startswith('non-conversion:')}
    scanned = sum(row['Units'] for name, row in conversion.items() if name.rsplit('/', 1)[1].endswith(('-reads', '-discriminants')))
    copied = sum(row['Units'] for name, row in conversion.items() if name.endswith('-copy'))
    opaque = sum(row['Units'] for name, row in counters.items() if 'opaque-input' in name)
    return {'sites': counters, 'observedExplicitByteReads': scanned if scanned else 'unmeasured',
            'observedExplicitCopiedBytes': copied if copied else 'unmeasured', 'opaqueArgumentBytesNotScans': opaque,
            'opaqueOrForbiddenToImpute': ['bulk equality', 'IndexByte', 'Sonic codec internals', 'runtime growth relocation', 'non-conversion transport'],
            'scope': 'symmetric named Go sites under context-owned scopes; never add engine-side counters to these totals (overlap); not hardware/cache traffic, allocator growth, codecs or all raw byte work'}


def artifact_metrics(arm, receipt):
    phases = ['empty', 'compiled', 'warmed', 'new-and-pinned', 'drained', 'released']
    require([row['Replicas'] for row in receipt['Samples']] == [1, 4, 4, 1], f'{arm}: missing calibration replica levels')
    rows = []
    for row in receipt['Samples']:
        compiled, control = row['Compiled'], row['Control']
        require(set(compiled) == set(control) == set(phases) and all(point['Bytes'] > 0 and point['Objects'] > 0 for point in (*compiled.values(), *control.values())),
                f'{arm}: incomplete isolated live-heap phase evidence')
        pinned, selected = row['PinnedOldPlans'], row['SelectedNewPlans']
        require(pinned == selected and (pinned >= 2 * row['Replicas'] if arm == 'candidate' else pinned == 0),
                f'{arm}: missing pinned direction executables or unexpected interpreter handles')
        def delta(phase, origin, field):
            return (compiled[phase][field] - compiled[origin][field]) - (control[phase][field] - control[origin][field])
        deltas = {phase: {field: delta(phase, 'empty', field) for field in ('Bytes', 'Objects')} for phase in phases[1:]}
        pinned = {field: delta('new-and-pinned', 'drained', field) for field in ('Bytes', 'Objects')}
        rows.append(row | {'controlAdjustedSinceEmpty': deltas, 'controlAdjustedPinnedOldOnly': pinned})
    require(all(row['FixtureSHA256'] == rows[0]['FixtureSHA256'] for row in rows), f'{arm}: artifact fixture changed between calibration windows')
    return {'samples': rows, 'scope': 'quiescent process, repeated post-GC live heap deltas with empty-registry scaffolding control and release endpoint; counts reachable GC allocations including code tapes, constants, diagnostics, map backing and closures; not process RSS, text segment bytes or a production-wide ownership total',
            'releasedResidualIsCalibrationNoiseNotArtifactBytes': True, 'fullyAttributedProductionCompiledLiveHeap': 'unmeasured'}


def graph_metrics(arm, graph, control):
    phases = ('empty', 'cold-compiled', 'verified', 'warm', 'switch-pinned', 'oldest-pin-released', 'cache-only', 'cache-cleared')
    require(graph['FixtureSHA256'] == control['FixtureSHA256'] and len(graph['FixtureSHA256']) == 8, f'{arm}: different graph/control inputs')
    owned, scaffold = graph['Phases'], control['Phases']
    require(set(owned) == set(scaffold) == set(phases), f'{arm}: graph/control phase mismatch')
    for phase in phases:
        for sample in (owned, scaffold):
            require(sample[phase]['Heap']['Bytes'] > 0 and sample[phase]['Heap']['Objects'] > 0 and
                    sample[phase]['CompilerCache']['Flights'] == 0, f'{arm}/{phase}: missing quiescent retained measurement')
        require(owned[phase]['Packages'] == scaffold[phase]['Packages'], f'{arm}/{phase}: mismatched package descriptors')
        require(scaffold[phase]['CompilerCache']['Pinned'] == scaffold[phase]['CompilerCache']['Weak'] == 0 and
                scaffold[phase]['ActiveHandles'] == scaffold[phase]['OldHandles'] == 0, f'{arm}/{phase}: contaminated control')
    require(all(owned[phase]['CompilerCache']['Pinned'] == 4 for phase in phases[1:-1]), f'{arm}: missing exact embedded preset roots')
    require(owned['cache-cleared']['CompilerCache']['Pinned'] == owned['cache-cleared']['CompilerCache']['Weak'] == 0,
            f'{arm}: compiler cache not removed')
    require(all(owned[phase]['ActivePairs'] == 0 for phase in ('warm', 'switch-pinned', 'oldest-pin-released')) and
            owned['oldest-pin-released']['OldHandles'] == 0, f'{arm}: obsolete pair roots or undrained old handles')
    if arm == 'candidate':
        require(owned['warm']['OldHandles'] >= len(owned['warm']['Packages']) and
                owned['switch-pinned']['OldHandles'] == owned['switch-pinned']['ActiveHandles'] == owned['oldest-pin-released']['ActiveHandles'],
                f'{arm}: selected VM roots did not survive publication')
    else:
        require(owned['switch-pinned']['OldHandles'] == 0, f'{arm}: unexpected interpreter handles')
    def delta(phase, origin):
        return {field: (owned[phase]['Heap'][field] - owned[origin]['Heap'][field]) -
                       (scaffold[phase]['Heap'][field] - scaffold[origin]['Heap'][field]) for field in ('Bytes', 'Objects')}
    return {'actual': owned, 'control': scaffold, 'fixtureSHA256': graph['FixtureSHA256'],
            'adjustedSinceEmpty': {phase: delta(phase, 'empty') for phase in phases[1:]},
            'adjustedOldestPinMarginal': delta('switch-pinned', 'oldest-pin-released'),
            'adjustedCompilerCacheMarginal': delta('cache-only', 'cache-cleared'),
            'adjustedVerificationMarginal': delta('verified', 'cold-compiled'),
            'adjustedPairAndNativeWarmMarginal': delta('warm', 'verified'),
            'scope': 'post-double-GC GC heap experiment, two fresh isolated processes with the same arm, fixture input buffers, compiler configuration, and registry scaffold; actual compiler/weak and pinned caches, verification memo, package, native and pair roots are kept live; captures maps/closures without sizing their layouts by reflection. Released endpoint residual is noise, not an artifact. Runtime pools, delayed cleanup, page/size classes and phase order remain sources of variation; not RSS, executable text or production byte-exact ownership.'}


def coverage_ledger(ready, case_metrics, run_ledger):
    metrics = {
        'gatewayCpu': {'kind': 'stock contractual', 'source': 'separate staged Windows performance runner; gateway process user+kernel CPU', 'here': 'unmeasured'},
        'conversionCpu': {'kind': 'post-correctness diagnostic, separate from these controls', 'source': 'conversion-owned root windows and independently attributed nested exclusions',
                          'unmeasured': ['unowned background runtime and GC CPU', 'sub-tick intervals']},
        'bytesScannedCopied': {'kind': 'explicit conversion and layout attribution', 'source': 'per-case owned site ledger, including work discarded before publication',
                               'notAdded': ['allocated bytes', 'logical resource bytes', 'engine counters overlapping Go probes', 'opaque library arguments']},
        'instructions': {'kind': 'static and dynamic', 'source': 'emitted selected tapes (mapping versus pair control) and executed regional visits',
                         'legacyUnit': 'old interpreter dispatches only; fused instruction inventory not applicable'},
        'retainedCompilationGraph': {'kind': 'root-controlled GC heap', 'source': 'per-arm fresh graph/control phases, actual rooted compilations and cache-only separation',
                                     'notAdded': ['directional address-span graph size', 'RSS', 'unrelated SQLite and transport state']},
        'allocationsGCGoHeapRSS': {'kind': 'separate post-approval process lane', 'source': 'gateway PID through exact HTTP completion and committed async batch release; peers and SQL transcript retrieval follow the sample; sampler and fault coordination remain'},
        'flushes': {'kind': 'gateway delivery', 'source': 'buffered/frame-write, successful flush and committed boundaries, recorded separately'},
    }
    cpu_boundaries = {
        'request': {'root': ['conversion.request', 'request.final-wire'], 'excludes': ['old scope resolver', 'candidate pre-decode route binding and callback selection', 'policy resolution/evidence', 'candidate cold pair compilation']},
        'response': {'root': ['response.convert', 'conversion.response-delivery-copy'], 'excludes': ['HTTP response body transport read', 'log sanitization before conversion', 'HTTP data delivery and continuation delivery callback registration']},
        'stream': {'root': ['stream.parse', 'conversion.stream-source', 'conversion.stream-source-finish', 'conversion.stream-finish', 'conversion.stream-output'], 'excludes': ['transport framing read', 'write', 'flush']},
        'session': {'root': ['session.translate-including-host', 'conversion.session-failure', 'conversion.session-finish', 'conversion.session-delivered.*'], 'excludes': ['read/write workers while doing network IO', 'ping and queue coordination']},
    }
    return {'contract': 'original conversion-engine-redesign §7.2 (no thresholds changed)', 'metrics': metrics, 'cpuBoundaries': cpu_boundaries,
            'arms': {arm: {lane: {'tagSelectionSHA256': entry[3]['selectionSHA256'], 'destinations': entry[3]['inputs'],
                                 'measurementCoverage': entry[3]['measurementCoverage']} for lane, entry in lane_map.items()} for arm, lane_map in ready.items()},
            'caseModes': {name: sorted({row['mode'] for row in run_ledger if row['case'] == name}) for name in sorted({row['case'] for row in run_ledger})},
            'reportedCases': sorted(case_metrics)}


def bind_child(args, output):
    evidence = output.parent
    packet = evidence / 'review-packet'
    receipt = packet / 'independent-review.json'
    runner = evidence / 'windows-correctness-runner.ps1'
    lock = perf.PROJECT / 'validation.lock'
    ticket = lock / 'child-owner.json'
    ticket_sha = sha(ticket)
    owner = read(ticket)
    lease_path = lock / 'owner.json'
    lease_sha = sha(lease_path)
    lease = read(lease_path)
    require(all(owner[key] == value for key, value in perf.REVIEW_ROUND.items())
            and lease['purpose'] == 'fix15-correctness' and lease['parentPID'] == owner['parentPID'] and lease['lease'] == owner['lease']
            and output.name == 'gateway-supplement' and ROOT == evidence / 'correctness-source'
            and evidence == perf.PROJECT / f"dsl3-check-{owner['runId']}"
            and args.fixture_tool.resolve() == perf.PROJECT / f"dsl3-supplement-{owner['runId']}.py"
            and owner['parentPID'] == os.getppid() and Path(owner['evidence']).resolve() == evidence
            and owner['tree'] == args.tree and owner['commit'] == args.candidate
            and owner['workingSHA256'] == args.working_sha256 and owner['runnerSHA256'] == args.validation_runner_sha256,
            'supplement must be a child of this exact correctness execution and lock owner')

    def verify():
        require(sha(ticket) == ticket_sha and sha(lease_path) == lease_sha and os.getppid() == owner['parentPID']
                and sha(receipt) == owner['reviewSHA256'] == sha(evidence / 'independent-review.json')
                and sha(runner) == owner['runnerSHA256'], 'correctness lock, runner or receipt drifted')
        require(perf.text('node', ROOT / 'scripts/verification/dsl3-review.mjs', packet, receipt, runner,
                          packet / 'transfer-candidate.sh', args.tree, 'transferred', owner['round'], owner['startingTree'], owner['freshAfter']) == args.tree,
                'bound full review missing')
        return owner

    verify()
    return verify


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--fixture-tool', type=Path, required=True)
    parser.add_argument('--baseline', type=Path, required=True)
    parser.add_argument('--candidate', required=True)
    parser.add_argument('--tree', required=True)
    parser.add_argument('--working-sha256', required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--validation-runner-sha256', required=True)
    parser.add_argument('--policy-proof', type=Path, required=True)
    args = parser.parse_args()
    require(os.name == 'nt' and all(path.resolve().is_relative_to(perf.PROJECT) for path in (ROOT, args.baseline, args.output, args.fixture_tool)), 'isolated Windows workspace required')
    output = args.output.resolve()
    assert_child = bind_child(args, output)
    environment = perf.RUNTIME | {'GOFLAGS': '-pgo=off'}
    require(all(perf.ENV.get(key, '') == value for key, value in environment.items()) and perf.text('go', 'version') == perf.GO_VERSION,
            'supplement requires the same fixed isolated Go/runtime environment')
    go = Path(shutil.which('go', path=perf.ENV['PATH'])).resolve()
    require(go == perf.PROJECT / 'toolchains/go/bin/go.exe', 'wrong supplement Go executable')
    old_source = args.baseline.resolve()
    require(old_source == output.parent / 'plain-oracle-source'
            and perf.text('git', 'rev-parse', 'HEAD', cwd=old_source) == BASELINE, 'supplement requires this run’s pinned old checkout')
    old_tree = perf.text('git', 'rev-parse', 'HEAD^{tree}', cwd=old_source)
    require(old_tree == perf.PINNED_TREES[BASELINE], 'supplement requires the pinned old tree')
    allowed = ['backend/protocol/builtin/' + name for name in (
        'conversion_corpus_test.go', 'conversion_corpus_cases_test.go', 'conversion_corpus_coverage_test.go',
        'conversion_corpus_generator_test.go', 'conversion_corpus_differential_test.go')]

    def check_source(arm, source, tree):
        require(not perf.text('git', 'ls-files', '--others', '--ignored', '--exclude-standard', '--', 'backend', 'scripts', cwd=source),
                f'{arm}: ignored build inputs in source checkout')
        if arm == 'baseline':
            for path in allowed:
                require(sha(source / path) == sha(ROOT / path), f'old harness input changed: {path}')
            return perf.text('node', ROOT / 'scripts/verification/dsl3-tree.mjs', source, tree, '-', output / 'baseline-allowed.json')
        return perf.text('node', ROOT / 'scripts/verification/dsl3-tree.mjs', source, tree)

    require(args.policy_proof.resolve() == output.parent / 'policy-oracle.stdout.log', 'policy identity proof must be from this correctness execution')
    policy_rekeys = verified_policy_rekeys(args.policy_proof)
    policy_sha = sha(args.policy_proof)
    output.mkdir()
    write(output / 'baseline-allowed.json', allowed)
    try:
        input_dir = output / 'fixtures'
        provenance = read(output.parent / 'plain-oracle-provenance.json')
        require(provenance['candidateTree'] == args.tree and provenance['round'] == assert_child()['round']
                and provenance['baselineCommit'] == BASELINE and provenance['baselineTree'] == old_tree
                and provenance['workingSHA256'] == check_source('baseline', old_source, old_tree)
                and provenance['executableSHA256'] == sha(output.parent / 'plain-oracle.test.exe'), 'old-side oracle provenance mismatch')
        phases, identities = fixtures(args.fixture_tool, old_source, input_dir)
        builtin_input = output / 'builtin-http-inputs.json'
        builtin_cases, builtin_origins = builtin_http_fixtures(old_source, builtin_input)
        builtin_sha = sha(builtin_input)
        sources = [('baseline', old_source, old_tree), ('candidate', ROOT, args.tree)]
        overlays = {}
        for arm, source, _ in sources:
            for lane in ('observation', 'timing'):
                directory = output / arm / lane
                directory.mkdir(parents=True)
                path, inputs = overlay(arm, source, directory / 'overlay', physical=lane == 'observation')
                verify_overlay(source, path, inputs)
                overlays[arm, lane] = path, inputs
        ready = {}
        for arm, source, tree in sources:
            working = check_source(arm, source, tree)
            if arm == 'candidate':
                require(working == args.working_sha256 and perf.text('git', 'rev-parse', 'HEAD', cwd=ROOT) == args.candidate, 'supplement candidate identity drifted')
            folder = output / arm
            commit = BASELINE if arm == 'baseline' else args.candidate
            ldflag = f'-X github.com/elysia-api/backend/server.AppCommit={commit}'
            ready[arm] = {}
            for lane in ('observation', 'timing'):
                physical = lane == 'observation'
                binary_folder = folder / lane
                path, inputs = overlays[arm, lane]
                binary = binary_folder / 'gateway.test.exe'
                verify_overlay(source, path, inputs)
                selection = binary_folder / 'tag-selection.json'
                integrity = ['node', ROOT / 'scripts/verification/dsl3-overlay-integrity.mjs']
                perf.run([*integrity, 'seal', source / 'backend', path, TAG, selection], source / 'backend', binary_folder, log='tag-selection')
                perf.run(['go', 'test', '-c', '-pgo=off', '-overlay', path, '-tags', TAG, f'-ldflags={ldflag}', '-o', binary, './server'], source / 'backend', binary_folder, log='build')
                perf.text(*integrity, 'verify', source / 'backend', path, TAG, selection, cwd=source / 'backend')
                verify_overlay(source, path, inputs)
                require(check_source(arm, source, tree) == working, 'instrumentation changed the underlying working tree')
                build_info = perf.text('go', 'version', '-m', binary)
                require(re.search(r':\s+go1\.27\.3\b', build_info) and ldflag in build_info
                        and all(re.search(rf'^\s*build\s+{key}={value}\s*$', build_info, re.MULTILINE)
                                for key, value in {'GOOS': 'windows', 'GOARCH': 'amd64', 'CGO_ENABLED': '0'}.items()), f'{arm}/{lane}: incomplete gateway test executable identity')
                perf.run([binary, '-test.list=^TestDSL3Supplement'], source / 'backend/server', binary_folder, log='tagged-tests')
                named_tests = (binary_folder / 'tagged-tests.log').read_text(encoding='utf-8').splitlines()
                require(sorted(named_tests) == sorted(REQUIRED_GATEWAY_TESTS), f'{arm}/{lane}: missing or extra tagged witnesses: {named_tests}')
                manifest = {'binarySHA256': sha(binary), 'overlaySHA256': sha(path), 'selectionSHA256': sha(selection), 'inputs': inputs, 'workingSHA256': working,
                            'taggedTestsSHA256': sha(binary_folder / 'tagged-tests.log'),
                            'tree': tree, 'commit': commit, 'buildInfo': build_info, 'physicalSplices': physical,
                            'measurementCoverage': measurement_coverage(arm, source, inputs) if physical else 'no supplemental scan/copy splices'}
                ready[arm][lane] = (binary, source, path, manifest)
            require(ready[arm]['observation'][3]['binarySHA256'] != ready[arm]['timing'][3]['binarySHA256'], 'traffic and timing binaries must differ')
            write(folder / 'binary.json', {lane: entry[3] for lane, entry in ready[arm].items()})
        def verify_inputs(arm, source, path, manifest, binary, file_names):
            assert_child()
            require(sha(binary) == manifest['binarySHA256'] and sha(path) == manifest['overlaySHA256'], 'instrumented binary or overlay drift')
            require(sha(binary.parent / 'tag-selection.json') == manifest['selectionSHA256'], 'tag selection evidence drift')
            require(sha(binary.parent / 'tagged-tests.log') == manifest['taggedTestsSHA256'], 'tagged test inventory drift')
            verify_overlay(source, path, manifest['inputs'])
            require(check_source(arm, source, manifest['tree']) == manifest['workingSHA256'], 'supplement source drift')
            for name in file_names:
                require(sha(input_dir / name) == identities[name]['sha256'], f'fixture changed: {name}')

        run_ledger = []
        def capture(arm, case, mode, test, files):
            binary, source, path, manifest = ready[arm]['observation' if mode == 'observe' else 'timing']
            verify_inputs(arm, source, path, manifest, binary, files)
            directory = output / 'cases' / case / arm / mode
            result = directory / 'result.json'
            perf.run([binary, f'-test.run=^{test}$', '-test.v', '-test.timeout=5m'], source / 'backend/server', directory,
                     {'ELYSIA_DSL3_SUPPLEMENT_CASE': case, 'ELYSIA_DSL3_SUPPLEMENT_INPUT': str(input_dir), 'ELYSIA_DSL3_SUPPLEMENT_OUTPUT': str(result),
                      'ELYSIA_DSL3_SUPPLEMENT_MODE': mode})
            log = directory / 'driver.log'
            lines = log.read_text(encoding='utf-8').splitlines()
            require(lines.count('=== RUN   ' + test) == 1
                    and len([line for line in lines if line.startswith('--- PASS: ' + test + ' (')]) == 1,
                    f'{case}/{arm}/{mode}: missing gateway witness')
            verify_inputs(arm, source, path, manifest, binary, files)
            receipt = read(result)
            require(receipt['Mode'] == mode and receipt['Commit'] == manifest['commit'], f'{case}/{arm}: wrong receipt mode or build identity')
            run_ledger.append({'arm': arm, 'case': case, 'mode': mode, 'test': test, 'result': 'pass', 'binarySHA256': manifest['binarySHA256'],
                               'fixtureSHA256': {name: identities[name]['sha256'] for name in files}, 'rawResultSHA256': sha(result), 'logSHA256': sha(log)})
            return directory, receipt

        builtin_results, builtin_evidence = {}, {}
        for arm in ready:
            binary, source, path, manifest = ready[arm]['timing']
            verify_inputs(arm, source, path, manifest, binary, [])
            directory = output / 'builtin-http' / arm
            result = directory / 'result.json'
            test = 'TestDSL3SupplementBuiltinGatewayMatrix'
            perf.run([binary, f'-test.run=^{test}$', '-test.v', '-test.timeout=5m'], source / 'backend/server', directory,
                     {'ELYSIA_DSL3_BUILTIN_FIXTURES': str(builtin_input), 'ELYSIA_DSL3_SUPPLEMENT_OUTPUT': str(result)})
            log = (directory / 'driver.log').read_text(encoding='utf-8')
            passes = re.findall(r'^\s*--- PASS: ' + test + r'/([^\s]+) \(', log, re.M)
            leaves = [name for name in passes if name.count('/') == 2]
            require(log.count('=== RUN   ' + test + '\n') == 1 and len(re.findall(r'^--- PASS: ' + test + r' \(', log, re.M)) == 1
                    and len(leaves) == len(builtin_cases) and set(leaves) == {row['Name'] for row in builtin_cases},
                    f'{arm}: missing successful named HTTP gateway matrix leaves')
            report = builtin_results[arm] = read(result)
            require(report['Commit'] == manifest['commit'] and report['Mode'] == 'builtin-http' and report['FixtureSHA256'] == builtin_sha
                    and sha(builtin_input) == builtin_sha and all(sha(old_source / name) == digest for name, digest in builtin_origins.items()),
                    f'{arm}: builtin route fixture or process identity drift')
            verify_inputs(arm, source, path, manifest, binary, [])
            builtin_evidence[arm] = {'commit': manifest['commit'], 'tree': manifest['tree'], 'pid': report['PID'],
                                     'binarySHA256': manifest['binarySHA256'], 'files': {name: sha(directory / name) for name in
                                     ('driver-command.json', 'driver.log', 'result.json')}}
        require(builtin_evidence['baseline']['binarySHA256'] != builtin_evidence['candidate']['binarySHA256'],
                'builtin HTTP evidence requires separately built old and candidate processes')
        compare_builtin_http(builtin_cases, builtin_results['baseline'], builtin_results['candidate'], policy_rekeys)
        builtin_receipt = output / 'builtin-http-ledger.json'
        write(builtin_receipt, {'fixtureSHA256': builtin_sha, 'pinnedFixtureSources': builtin_origins, 'arms': builtin_evidence,
                               'orderedCrossDirections': 12, 'selfDirections': 4, 'leaves': [row['Name'] for row in builtin_cases],
                               'scope': 'real authenticated Hertz ingress, loopback provider, HTTP JSON and SSE; independent pinned old executable; frozen conversion corpora are separate',
                               'excluded': ['builtin NDJSON and WebSocket (not declared by the four builtins)', 'sentinel-terminated provider streams in this EOF+trailer slice',
                                            'task, count, model-discovery, Agent, and live-provider operations are not this matrix']})

        case_metrics = {}
        for case, retention in [(case, False) for case in phases] + [('concurrent-activation-v1', True)]:
            per_case = {}
            label = 'retained-activation' if retention else case
            case_metrics[label] = {}
            for arm in ready:
                if retention:
                    directory, per_case[arm] = capture(arm, case, 'retention', 'TestDSL3SupplementProcess', identities)
                else:
                    _, per_case[arm] = capture(arm, case, 'observe', 'TestDSL3SupplementProcess', identities)
                    observed = per_case[arm]
                    case_metrics[label][arm] = {'process': 'unmeasured before separate performance approval', 'stages': 'unmeasured before separate performance approval',
                                                 'engineBoundaries': observed['Engine'], 'delivery': observed_delivery(observed),
                                                 'symmetricPhysicalSites': physical_report(case, observed['Traffic'], ['request.parse'] if observed['ProviderCalls'] else [])}
                require(per_case[arm]['RequestSHA256'] == identities[f'{case}/request.json']['sha256'], 'wrong gateway request fixture')
                if retention:
                    require(not per_case[arm]['Engine'] and not per_case[arm]['Traffic'] and not per_case[arm]['StageCPU'] and not per_case[arm]['MeasuredProcessCPU'], 'retention overlapped process timing or tracing')
                    result_data = per_case[arm]['Retained']
                    for phase in ('before-compile', 'compiled', 'activation-pinned', 'warm-drained'):
                        point = result_data[phase]
                        profile = directory / (phase + '.heap.pb.gz')
                        require(point['profile'] == profile.name and point['heapAlloc'] > 0 and point['heapObjects'] > 0
                                and point['workingSet'] > 0 and point['memProfileRate'] > 0 and point['forcedGCCyclesSinceStart'] > 0 and profile.stat().st_size > 0,
                                f'{arm}: invalid retained checkpoint {phase}')
                        point['profileSHA256'] = sha(profile)
                    if arm == 'candidate':
                        graph = result_data['afterDrain']
                        require(set(BUILTINS).issubset(graph['activeCompiledRoots']) and graph['sizedReachablePayloadBytes'] > 0,
                                'retention drain did not observe the resident compiled preset graph')
                    case_metrics[label][arm] = {'heapCheckpoints': result_data, 'fullyAttributedCompiledLiveHeap': 'unmeasured'}
            if retention:
                compare_transcript(case, per_case['baseline'], per_case['candidate'], policy_rekeys)
            else:
                compare(case, per_case['baseline'], per_case['candidate'], policy_rekeys)
            write(output / 'metrics.json', case_metrics)
        socket = 'ws-cross-session-v1'
        transcript = {}
        case_metrics[socket] = {}
        socket_directions = ('decode_event', 'encode_event', 'decode_client_event', 'encode_upstream_event')
        for arm in ready:
            _, observed = capture(arm, socket, 'observe', 'TestDSL3SupplementSocketProcess', [f'{socket}/steps.json'])
            require(not observed['StageCPU'], 'socket correctness unexpectedly executed timing probes')
            if arm == 'candidate':
                require_selected(observed['Engine'], socket_directions, socket)
                for direction, count in [('encode_event', 10), ('encode_upstream_event', 6)]:
                    writes = observed['Engine']['regions'].get(direction + '/transport', [])
                    require(sum(row['FramesAcknowledged'] for row in writes) == count
                            and sum(row['WriteAttempts'] for row in writes) == count and sum(row['PayloadAcknowledged'] for row in writes) > 0,
                            f'{socket}: actual {direction} writes or acknowledgements changed')
            else:
                require(observed['Engine']['planDispatches'] > 0, 'missing old socket conversion observation')
            case_metrics[socket][arm] = {'engineBoundaries': observed['Engine'], 'stages': 'unmeasured before separate performance approval',
                                         'symmetricPhysicalSites': physical_report(socket, observed['Traffic'], ['session.parse'])}
            remove = {'Mode', 'Commit', 'Engine', 'StageCPU', 'Traffic'}
            transcript[arm] = {key: value for key, value in observed.items() if key not in remove}
            transcript[arm]['Settlements'] = comparable_settlements(socket, transcript[arm], 2, policy_rekeys if arm == 'baseline' else None)
        require(transcript['baseline'] == transcript['candidate'], 'independent real WebSocket bytes, terminal status or usage differed')
        isolated = 'isolated-compiled-artifacts'
        case_metrics[isolated] = {}
        case_metrics['async-usage-settlement'] = {}
        for arm in ready:
            capture(arm, 'continuous-conversion-ownership', 'stage-cpu', 'TestDSL3SupplementContinuousOwnership', [])
            _, delayed = capture(arm, 'malformed-tail-v1', 'settlement-control', 'TestDSL3SupplementUsageSettlement', ['malformed-tail-v1/request.json'])
            require(delayed['Status'] == 400 and delayed['ProviderCalls'] == 0 and not delayed['StageCPU'] and not delayed['MeasuredProcessCPU'],
                    f'{arm}: asynchronous settlement control did not cover the local failure path')
            case_metrics['async-usage-settlement'][arm] = settlement_boundary('malformed-tail-v1', delayed, control=True)
            _, artifacts = capture(arm, isolated, 'isolated-artifacts', 'TestDSL3SupplementArtifactProcess', [])
            case_metrics[isolated][arm] = artifact_metrics(arm, artifacts)
            partial, write_error, healthy, late_failure = (case_metrics[case][arm]['delivery'] for case in (
                'failed-third-flush-v1', 'failing-stream-write-v1', 'ordinary-stream-v1', 'malformed-after-flush-v1'))
            require(partial['clientPayloadSHA256'] == write_error['clientPayloadSHA256'] != healthy['clientPayloadSHA256']
                    and 0 < partial['clientPayloadBytes'] == write_error['clientPayloadBytes'] < healthy['clientPayloadBytes'],
                    f'{arm}: buffered-only third frame escaped the client prefix, or the prefix was admitted as complete')
            require(late_failure['clientTrailers']['X-Elysia-Stream-Error'] == ['protocol_stream_error']
                    and healthy['clientReadComplete'] is True and not any((healthy['clientTrailers'] or {}).values()),
                    f'{arm}: healthy completion or late trailer failure was not distinguished')
        graph_case = 'controlled-compilation-roots'
        case_metrics[graph_case] = {}
        case_metrics['compiled-static-inventory'] = {}
        for arm in ready:
            samples = []
            order = [('retained-control', 'retained-graph'), ('retained-graph', 'retained-control')]
            for index, modes in enumerate(order):
                results = {mode: capture(arm, f'{graph_case}-{index}', mode, 'TestDSL3SupplementCompilationRoots', [])[1] for mode in modes}
                samples.append(graph_metrics(arm, results['retained-graph'], results['retained-control']))
            require(samples[0]['fixtureSHA256'] == samples[1]['fixtureSHA256'], f'{arm}: repeated retained experiment inputs drifted')
            case_metrics[graph_case][arm] = samples
            _, inventory = capture(arm, 'compiled-static-inventory', 'static-inventory', 'TestDSL3SupplementCompilationRoots', [])
            require(inventory['FixtureSHA256'] == samples[0]['fixtureSHA256'], f'{arm}: inventory measured a different artifact set')
            counts = inventory['Inventory']
            if arm == 'candidate':
                require(all(any(key.startswith('standalone/') and f'/directions/{direction}' in key and row['MappingInstructions'] > 0
                                for key, row in counts.items()) for direction in ('decode_request', 'encode_request', 'decode_event', 'encode_event')),
                        'incomplete emitted static VM inventory')
            else:
                require(counts == 'not applicable: old interpreter has no fused instruction tape', 'old inventory invented instruction counters')
            case_metrics['compiled-static-inventory'][arm] = counts
        write(output / 'metrics.json', case_metrics)
        write(output / 'run-ledger.json', run_ledger)
        write(output / 'measurement-coverage.json', coverage_ledger(ready, case_metrics, run_ledger))
        owner = assert_child()
        require(sha(args.policy_proof) == policy_sha, 'policy equivalence proof changed during supplement')
        write(output / 'supplement-completed.json', {**perf.REVIEW_ROUND, 'tree': args.tree, 'commit': args.candidate, 'runnerSHA256': args.validation_runner_sha256, 'reviewSHA256': owner['reviewSHA256'], 'cases': list(phases),
             'socket': {'case': socket, 'kind': 'independent pinned old-process comparison, not frozen output', 'attribution': 'observed pair directions; thread timing requires the separately authorized diagnostics'},
            'policyOracleSHA256': policy_sha, 'fixtureManifestSHA256': sha(output / 'fixtures.json'),
             'instrumentedOnly': True, 'processMetricsScope': 'unmeasured in correctness; separate post-approval gateway PID diagnostics with separate client and provider peers',
             'stageCPU': 'continuous conversion-root Windows GetThreadTimes user+kernel and nested exclusions on the actual context-owned goroutines; independent of whole-process CPU and wall time',
             'retained': 'live gateway checkpoints plus fresh, isolated GC controls for all loaded package and compiler/pair roots',
             'metricsSHA256': sha(output / 'metrics.json'),
             'builtinHTTPLedgerSHA256': sha(builtin_receipt),
             'runLedgerSHA256': sha(output / 'run-ledger.json'),
             'measurementCoverageSHA256': sha(output / 'measurement-coverage.json'),
             'measurementManifestsSHA256': {arm: sha(output / arm / 'binary.json') for arm in ready},
             'primaryResults': 'unmeasured in this lane'})
    except Exception as error:
        write(output / 'first-failure.json', {'reason': str(error)})
        raise


if __name__ == '__main__':
    main()
