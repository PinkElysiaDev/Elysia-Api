package protocol

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"github.com/elysia-api/backend/protocol/vm"
)

// --- vm_runtime.go ---

type vmCallFrame struct {
	regs         [3]vmVal
	addr         uint32
	returnPC     uint32
	returnReg    uint8
	directWire   bool
	nativeSlot   uint8
	nativeDirect bool
}

type vmNativeDirectFrame struct {
	directStart         int
	directMeterNodes    int
	directMeterDepth    int
	directMeterMaxDepth int
	directForwardValid  bool
	directForwardSteps  uint
	directSchema        *wireSchemaPlan
}

type vmObjectFrame struct {
	container         *jsonOutputNode
	logical, encoded  int
	group             uint32
	object            bool
	writesWire        bool
	writesDirect      bool
	isFrameBatchRoot  bool
	callDepth         uint16
	directStart       int
	directCount       int
	directShape       wireForwardObject
	directSchema      *wireSchemaPlan
	directMarkPending bool
}

type vmStreamFrame struct {
	key    JSONOutput
	strKey string
	buffer *pendingStreamBuffer
}

type vmOperandFrame struct {
	start, logical int
}

type vmUnwindKind uint8

const (
	vmUnwindScope vmUnwindKind = iota
	vmUnwindIndex
	vmUnwindBind
	vmUnwindBorrow
	vmUnwindIteration
	vmUnwindLoop
)

type vmUnwindFrame struct {
	kind     vmUnwindKind
	state    *evaluation
	scope    *evalPoolEntry
	reader   *planObjectReader
	index    *outputIndex
	slot     uint32
	previous JSONOutput
	register vmBinding
	origin   nativeLocation
	borrow   *valueReader
}

type vmBinding struct {
	value vmVal
	set   bool
}

type vmRuntime struct {
	program         *documentExecutable
	state           *evaluation
	rootState       *evaluation
	wire            *documentWireOutput
	direct          *vmDirectWriter
	tape            *vmTape
	firstCharge     bool
	observed        bool
	calls           []vmCallFrame
	objects         []vmObjectFrame
	loops           []*documentLoopState
	streams         []vmStreamFrame
	operands        []vmVal
	bindings        []vmBinding
	assemblers      []vmOperandFrame
	pointers        []*strings.Builder
	unwind          []vmUnwindFrame
	nativeDirects   []vmNativeDirectFrame
	evalStorage     evaluation
	bindingsStorage [8]JSONOutput
}

var vmRuntimePool = sync.Pool{New: func() any { return new(vmRuntime) }}

func (program *documentExecutable) executeBytecode(root uint32, state *evaluation, alreadyCharged bool, wire *documentWireOutput) (plannedOutput, error) {
	if !program.hasRootAddress(root) {
		return plannedOutput{}, fmt.Errorf("mapping has no admitted instruction root")
	}
	if state.budget == nil && state.control != nil {
		state.budget = &state.control.budget
		if state.valueReader == nil {
			state.valueReader = &state.control.reader
		}
	}
	if simple := program.bytecode.Instruction(program.bytecode.Entries[root].PC); simple.Op == vm.OpRead || simple.Op == vm.OpLoadConst || simple.Op == vm.OpLoadOmit {
		return program.evalSimple(simple, root, state, alreadyCharged)
	}
	return program.execBytecode(root, state, alreadyCharged, wire)
}

func (program *documentExecutable) evalSimple(ins vm.Instr, root uint32, state *evaluation, alreadyCharged bool) (plannedOutput, error) {
	runtime := vmRuntime{program: program, state: state, firstCharge: alreadyCharged, observed: state.documentTrace != nil}
	out, err := runtime.leafRegister(ins, program.bytecode.Entries[root])
	if err != nil {
		return plannedOutput{}, locateMappingError(program.path(root), err)
	}
	return runtime.planned(out), nil
}

func (program *documentExecutable) execBytecode(root uint32, state *evaluation, alreadyCharged bool, wire *documentWireOutput) (plannedOutput, error) {
	output, err := program.execRegisters(root, state, alreadyCharged, wire, nil)
	return plannedOutput{output: output.scalarOutput(), bytes: output.bytes()}, err
}

func (program *documentExecutable) execPooledRegisters(root uint32, state evaluation) (vmVal, error) {
	rt := vmRuntimePool.Get().(*vmRuntime)
	out, err := program.execWithRuntime(rt, root, state)
	vmRuntimePool.Put(rt)
	return out, err
}

func (program *documentExecutable) execWithRuntime(rt *vmRuntime, root uint32, state evaluation) (vmVal, error) {
	entry := program.bytecode.Entries[root]
	first := program.bytecode.Instruction(entry.PC)
	rt.evalStorage = state
	active := &rt.evalStorage
	active.nativeRegions = nil
	usedLocalBindings := false
	if count := int(program.bindingCount(root)); count > len(active.bindings) && len(active.bindings) == 0 && count <= len(rt.bindingsStorage) {
		clear(rt.bindingsStorage[:count])
		active.bindings = rt.bindingsStorage[:count]
		usedLocalBindings = true
	}
	if active.budget == nil && active.control != nil {
		active.budget = &active.control.budget
		if active.valueReader == nil {
			active.valueReader = &active.control.reader
		}
	}
	active.checkCancellationOnNextStep()
	rt.program, rt.state, rt.rootState, rt.wire, rt.direct, rt.firstCharge = program, active, active, nil, nil, false
	rt.observed = false
	rt.tape = nil
	var out vmVal
	var err error
	if first.Op == vm.OpRead || first.Op == vm.OpLoadConst || first.Op == vm.OpLoadOmit {
		out, err = rt.leafRegister(first, entry)
		if err != nil {
			err = locateMappingError(program.path(root), err)
		}
	} else {
		rt.calls = append(rt.calls, vmCallFrame{addr: root})
		out, err = rt.run(entry.PC)
		for len(rt.unwind) != 0 {
			rt.leave(err)
		}
	}
	if usedLocalBindings {
		clear(active.bindings)
	}
	rt.evalStorage = evaluation{}
	rt.clear()
	return out, err
}

func (program *documentExecutable) execRegisters(root uint32, state *evaluation, alreadyCharged bool, wire *documentWireOutput, tape *vmTape) (vmVal, error) {
	return program.execRegistersDirect(root, state, alreadyCharged, wire, nil, tape)
}

func (program *documentExecutable) execRegistersDirect(root uint32, state *evaluation, alreadyCharged bool, wire *documentWireOutput, direct *vmDirectWriter, tape *vmTape) (vmVal, error) {
	var runtime *vmRuntime
	if tape != nil {
		runtime = tape.runtime
	}
	pooled := runtime == nil
	if pooled {
		runtime = vmRuntimePool.Get().(*vmRuntime)
	}
	runtime.program, runtime.state, runtime.rootState, runtime.wire, runtime.direct, runtime.firstCharge = program, state, state, wire, direct, alreadyCharged
	runtime.observed = state.documentTrace != nil
	runtime.tape = tape
	if tape != nil {
		tape.program = program
		tape.reader = state.coreReader
		if tape.reader.cache == nil && state.cache != nil {
			tape.reader.cache = state.cache
		}
		count := int(program.bindingCount(root))
		if cap(runtime.bindings) < count {
			runtime.bindings = make([]vmBinding, count)
		} else {
			runtime.bindings = runtime.bindings[:count]
		}
	}
	runtime.calls = append(runtime.calls, vmCallFrame{addr: root, directWire: wire != nil || direct != nil})
	out, err := runtime.run(program.bytecode.Entries[root].PC)
	for len(runtime.unwind) != 0 {
		runtime.leave(err)
	}
	runtime.clear()
	if pooled {
		vmRuntimePool.Put(runtime)
	}
	return out, err
}

func (rt *vmRuntime) clear() {
	rt.program, rt.state, rt.rootState, rt.wire, rt.direct = nil, nil, nil, nil, nil
	rt.tape = nil
	rt.calls = recycleVMStack(rt.calls)
	rt.objects = recycleVMStack(rt.objects)
	rt.loops = recycleVMStack(rt.loops)
	rt.streams = recycleVMStack(rt.streams)
	rt.operands = recycleVMStack(rt.operands)
	rt.bindings = recycleVMStack(rt.bindings)
	rt.assemblers = recycleVMStack(rt.assemblers)
	rt.pointers = recycleVMStack(rt.pointers)
	rt.unwind = recycleVMStack(rt.unwind)
	rt.nativeDirects = recycleVMStack(rt.nativeDirects)
}

func (rt *vmRuntime) output(register vmVal) JSONOutput { return rt.tape.output(register) }

func (rt *vmRuntime) planned(register vmVal) plannedOutput {
	return plannedOutput{output: rt.output(register), bytes: register.bytes()}
}

func recycleVMStack[T any](stack []T) []T {
	if cap(stack) > 256 {
		return nil
	}
	clear(stack)
	return stack[:0]
}

func popVMStack[T any](stack *[]T) T {
	last := len(*stack) - 1
	value := (*stack)[last]
	var zero T
	(*stack)[last] = zero
	*stack = (*stack)[:last]
	return value
}

func (rt *vmRuntime) charge() error {
	if rt.observed {
		rt.state.noteDocumentInstruction()
	}
	if rt.firstCharge {
		rt.firstCharge = false
		return nil
	}
	return rt.state.advance()
}

func (rt *vmRuntime) inlineLeaf(address uint32, prepaid bool) (vmVal, error) {
	node := rt.program.bytecode.Entries[address]
	output, err := rt.leafCharged(rt.program.bytecode.Instruction(node.PC), node, prepaid)
	if err != nil {
		return vmVal{}, locateMappingError(rt.program.pathText(node.Path), err)
	}
	return output, nil
}

func vmPlainQuotedString(raw string) bool {
	return len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && strings.IndexByte(raw, '\\') < 0
}

func vmValEqual(left, right vmVal) (matched, decided bool) {
	lt, rt := left.tag(), right.tag()
	switch lt {
	case vmText:
		switch rt {
		case vmText:
			return left.raw == right.raw, true
		case vmSpan:
			if vmPlainQuotedString(right.raw) {
				return len(right.raw) == len(left.raw)+2 && right.raw[1:len(right.raw)-1] == left.raw, true
			}
			if len(right.raw) > 0 && right.raw[0] != '"' && right.raw[0] != ' ' && right.raw[0] != '\t' && right.raw[0] != '\r' && right.raw[0] != '\n' {
				return false, true
			}
		case vmOmit, vmNull, vmTrue, vmFalse, vmInteger, vmObject, vmArray:
			return false, true
		}
	case vmSpan:
		switch rt {
		case vmText:
			if vmPlainQuotedString(left.raw) {
				return len(left.raw) == len(right.raw)+2 && left.raw[1:len(left.raw)-1] == right.raw, true
			}
			if len(left.raw) > 0 && left.raw[0] != '"' && left.raw[0] != ' ' && left.raw[0] != '\t' && left.raw[0] != '\r' && left.raw[0] != '\n' {
				return false, true
			}
		case vmSpan:
			if vmPlainQuotedString(left.raw) && vmPlainQuotedString(right.raw) {
				return left.raw == right.raw, true
			}
			if (left.raw == "true" || left.raw == "false" || left.raw == "null") && (right.raw == "true" || right.raw == "false" || right.raw == "null") {
				return left.raw == right.raw, true
			}
		case vmTrue:
			if left.raw == "true" {
				return true, true
			}
			if len(left.raw) > 0 && left.raw[0] != 't' && left.raw[0] != ' ' && left.raw[0] != '\t' && left.raw[0] != '\r' && left.raw[0] != '\n' {
				return false, true
			}
		case vmFalse:
			if left.raw == "false" {
				return true, true
			}
			if len(left.raw) > 0 && left.raw[0] != 'f' && left.raw[0] != ' ' && left.raw[0] != '\t' && left.raw[0] != '\r' && left.raw[0] != '\n' {
				return false, true
			}
		case vmNull:
			if left.raw == "null" {
				return true, true
			}
			if len(left.raw) > 0 && left.raw[0] != 'n' && left.raw[0] != ' ' && left.raw[0] != '\t' && left.raw[0] != '\r' && left.raw[0] != '\n' {
				return false, true
			}
		case vmOmit:
			return false, true
		}
	case vmOmit:
		return rt == vmOmit, true
	case vmTrue:
		switch rt {
		case vmTrue:
			return true, true
		case vmFalse, vmNull, vmOmit, vmText, vmInteger, vmObject, vmArray:
			return false, true
		case vmSpan:
			if right.raw == "true" {
				return true, true
			}
			if len(right.raw) > 0 && right.raw[0] != 't' && right.raw[0] != ' ' && right.raw[0] != '\t' && right.raw[0] != '\r' && right.raw[0] != '\n' {
				return false, true
			}
		}
	case vmFalse:
		switch rt {
		case vmFalse:
			return true, true
		case vmTrue, vmNull, vmOmit, vmText, vmInteger, vmObject, vmArray:
			return false, true
		case vmSpan:
			if right.raw == "false" {
				return true, true
			}
			if len(right.raw) > 0 && right.raw[0] != 'f' && right.raw[0] != ' ' && right.raw[0] != '\t' && right.raw[0] != '\r' && right.raw[0] != '\n' {
				return false, true
			}
		}
	case vmNull:
		switch rt {
		case vmNull:
			return true, true
		case vmTrue, vmFalse, vmOmit, vmText, vmInteger, vmObject, vmArray:
			return false, true
		case vmSpan:
			if right.raw == "null" {
				return true, true
			}
			if len(right.raw) > 0 && right.raw[0] != 'n' && right.raw[0] != ' ' && right.raw[0] != '\t' && right.raw[0] != '\r' && right.raw[0] != '\n' {
				return false, true
			}
		}
	case vmInteger:
		switch rt {
		case vmInteger:
			return left.word == right.word, true
		case vmOmit, vmNull, vmTrue, vmFalse, vmText, vmObject, vmArray:
			return false, true
		}
	}
	return false, false
}

func (rt *vmRuntime) compareLeafPair(node vm.Entry, leftAddr, rightAddr uint32) (vmVal, error) {
	return rt.compareLeafPairCharged(node, leftAddr, rightAddr, false)
}

func (rt *vmRuntime) compareLeafPairCharged(node vm.Entry, leftAddr, rightAddr uint32, prepaid bool) (vmVal, error) {
	state := rt.state
	bytecode := &rt.program.bytecode
	rightNode := bytecode.Entries[rightAddr]
	rightIns := bytecode.Instruction(rightNode.PC)
	if rightIns.Op == vm.OpLoadConst && !rt.observed && state.documentTrace == nil {
		rightRaw := bytecode.Texts[rightIns.K]
		reader := state.valueReader
		state.valueReader = &scalarInputReader
		left, err := rt.inlineLeaf(leftAddr, prepaid)
		state.valueReader = reader
		if err != nil {
			return vmVal{}, err
		}
		limit := state.budget.limits.BufferBytes
		if left.bytes()+1 > limit {
			if err := rt.program.checkBuffer(state, node.Path, left.bytes()+1); err != nil {
				return vmVal{}, err
			}
		}
		if !prepaid {
			if err := rt.charge(); err != nil {
				return vmVal{}, locateMappingError(rt.program.pathText(rightNode.Path), err)
			}
		}
		if len(rightRaw) > limit || left.bytes()+len(rightRaw)+2 > limit {
			if err := rt.program.checkBuffer(state, rightNode.Path, len(rightRaw)); err != nil {
				return vmVal{}, locateMappingError(rt.program.pathText(rightNode.Path), err)
			}
			if err := rt.program.checkBuffer(state, node.Path, left.bytes()+len(rightRaw)+2); err != nil {
				return vmVal{}, err
			}
		}
		right := vmRawScalar(rightRaw)
		if matched, decided := vmValEqual(left, right); decided {
			return vmBoolean(matched), nil
		}
		matched, err := compareObservedPlannedOutputs(rt.output(left), rt.output(right), nil, EngineRegion{})
		return vmBoolean(matched), err
	}
	reader := state.valueReader
	state.valueReader = &scalarInputReader
	left, err := rt.inlineLeaf(leftAddr, prepaid)
	if err == nil {
		err = rt.program.checkBuffer(state, node.Path, left.bytes()+1)
	}
	var right vmVal
	if err == nil {
		right, err = rt.inlineLeaf(rightAddr, prepaid)
	}
	if err == nil {
		err = rt.program.checkBuffer(state, node.Path, left.bytes()+right.bytes()+2)
	}
	state.valueReader = reader
	if err != nil {
		return vmVal{}, err
	}
	if matched, decided := vmValEqual(left, right); decided {
		return vmBoolean(matched), nil
	}
	matched, err := compareObservedPlannedOutputs(rt.output(left), rt.output(right), nil, EngineRegion{})
	return vmBoolean(matched), err
}

func (rt *vmRuntime) leafRegister(ins vm.Instr, node vm.Entry) (vmVal, error) {
	return rt.leafCharged(ins, node, false)
}

func (rt *vmRuntime) leafCharged(ins vm.Instr, node vm.Entry, prepaid bool) (vmVal, error) {
	if ins.Op == vm.OpLoadConst {
		if !prepaid {
			if err := rt.charge(); err != nil {
				return vmVal{}, err
			}
		}
		raw := rt.program.bytecode.Texts[ins.K]
		if len(raw) > rt.state.budget.limits.BufferBytes {
			if err := rt.program.checkBuffer(rt.state, node.Path, len(raw)); err != nil {
				return vmVal{}, err
			}
		}
		return vmRawScalar(raw), nil
	}
	if ins.Op == vm.OpLoadOmit {
		if !prepaid {
			if err := rt.charge(); err != nil {
				return vmVal{}, err
			}
		}
		return vmVal{}, nil
	}
	var value plannedOutput
	var err error
	source := rt.program.readSource(node)
	if ins.Op == vm.OpRead {
		if source == "state" && ins.K == 0 && len(rt.state.streamTransaction.slotRegions()) == 0 && rt.state.capture == nil {
			if !prepaid {
				if err := rt.charge(); err != nil {
					return vmVal{}, err
				}
			}
			slot := int(rt.program.entryOperands(node).slot)
			var raw string
			if slot < len(rt.state.streamSlots) {
				raw = rt.state.streamSlots[slot].raw
			}
			if raw == "" {
				if node.Flags()&documentRequired != 0 {
					return vmVal{}, fmt.Errorf("%s: required field is absent", rt.program.pathText(node.Path))
				}
				return vmVal{}, nil
			}
			if len(raw) > rt.state.budget.limits.BufferBytes {
				if err := rt.program.checkBuffer(rt.state, node.Path, len(raw)); err != nil {
					return vmVal{}, err
				}
			}
			return vmRawScalar(raw), nil
		}
		if rt.tape != nil {
			switch source {
			case "item":
				if item := rt.state.itemRegister; !item.absent() {
					return rt.readTapeRegister(node, ins.K, prepaid, item)
				}
			case "binding":
				slot := rt.program.entryOperands(node).slot
				if int(slot) < len(rt.bindings) && rt.bindings[slot].set {
					return rt.readTapeRegister(node, ins.K, prepaid, rt.bindings[slot].value)
				}
			case "input":
				if input := rt.state.scopedRegister; !input.absent() {
					return rt.readTapeRegister(node, ins.K, prepaid, input)
				}
			}
		}
		if rt.state.useCoreSlots && !rt.observed &&
			(source == "root" || source == "input" && !rt.state.hasScopedInput) {
			return rt.readCoreRegister(node, ins.K, prepaid, source)
		}
	}
	if ins.Op == vm.OpRead && rt.state.hasOutputReader(source) {
		plan := rt.program.readOperands(node, ins.K)
		rt.state.noteDocumentInstruction()
		rt.firstCharge = false
		if prepaid {
			var output JSONOutput
			output, _, err = plan.readOutput(rt.state)
			if err == nil && !output.IsZero() {
				value = plannedOutput{output, normalizedOutputBytes(output)}
			}
		} else {
			value, err = plan.buildReadOutput(rt.state)
		}
	} else if prepaid || rt.chargeLeaf(&err) {
		if ins.Op == vm.OpRead {
			plan := rt.program.readOperands(node, ins.K)
			value, err = plan.readValue(rt.state)
		}
	}
	if err == nil && value.bytes > rt.state.budget.limits.BufferBytes {
		err = rt.program.checkBuffer(rt.state, node.Path, value.bytes)
	}
	return vmRegister(value), err
}

func (rt *vmRuntime) readTapeRegister(node vm.Entry, pointer uint32, prepaid bool, parent vmVal) (vmVal, error) {
	rt.firstCharge = false
	if !prepaid {
		if err := rt.state.advance(); err != nil {
			return vmVal{}, locateMappingError(rt.program.pathText(node.Path), err)
		}
	}
	path := rt.program.corePath(pointer)
	var value vmVal
	var err error
	if parent.tag() == vmCore && len(path.parts) != 0 {
		path.tape = rt.tape
		switch parent.coreKind() {
		case vmCoreNode:
			value, err = readSlotNode((*Node)(parent.ref), path, rt.state.coreReader)
		case vmCoreTool:
			value, err = readSlotTool((*Tool)(parent.ref), path, rt.state.coreReader)
		default:
			value, err = rt.tape.readPointer(parent, path.text, rt.state.valueReader, rt.state.objectReader)
		}
	} else {
		value, err = rt.tape.readPointer(parent, path.text, rt.state.valueReader, rt.state.objectReader)
	}
	return rt.checkBorrowedRegister(node, value, err)
}

func (rt *vmRuntime) chargeLeaf(err *error) bool {
	*err = rt.charge()
	return *err == nil
}

func (rt *vmRuntime) readCoreRegister(node vm.Entry, pointer uint32, prepaid bool, source string) (vmVal, error) {
	rt.firstCharge = false
	if !prepaid {
		if err := rt.state.advance(); err != nil {
			return vmVal{}, locateMappingError(rt.program.pathText(node.Path), err)
		}
	}
	path := rt.program.corePath(pointer)
	path.tape = rt.tape
	var value vmVal
	var err error
	target := rt.state.coreDocument
	if source == "input" && rt.state.coreInput != nil {
		target = rt.state.coreInput
	}
	switch document := target.(type) {
	case *Request:
		value, err = readSlotRequestPointer(document, path, rt.state.coreReader)
	case *Response:
		value, err = readSlotResponsePointer(document, path, rt.state.coreReader)
	case *Event:
		value, err = readSlotEventPointer(document, path, rt.state.coreReader)
	case *Node:
		value, err = readSlotNode(document, path, rt.state.coreReader)
	case *ResponseMetadata:
		value, err = readSlotResponseMetadata(document, path, rt.state.coreReader)
	case *Tool:
		value, err = readSlotTool(document, path, rt.state.coreReader)
	default:
		if source == "input" && rt.state.inputReader != nil {
			value, err = coreFallbackSlot(rt.state.inputReader(path.text))
		} else {
			value, err = coreFallbackSlot(rt.state.rootReader(path.text))
		}
	}
	return rt.checkBorrowedRegister(node, value, err)
}

func (rt *vmRuntime) checkBorrowedRegister(node vm.Entry, value vmVal, err error) (vmVal, error) {
	if err != nil {
		return vmVal{}, fmt.Errorf("%s: %w", rt.program.pathText(node.Path), err)
	}
	if value.absent() {
		if node.Flags()&documentRequired != 0 {
			return vmVal{}, fmt.Errorf("%s: required field is absent", rt.program.pathText(node.Path))
		}
		return value, nil
	}
	return value, rt.program.checkBuffer(rt.state, node.Path, value.bytes())
}

func (rt *vmRuntime) enterScope(slot uint32, kind vmUnwindKind, child evaluation, reader *planObjectReader, index *outputIndex) {
	scope := evalPool.Get().(*evalPoolEntry)
	scope.eval = child
	rt.unwind = append(rt.unwind, vmUnwindFrame{kind: kind, state: rt.state, scope: scope, reader: reader, index: index, slot: slot})
	rt.state = &scope.eval
}

func (rt *vmRuntime) bind(slot, sourceAddr uint32, value vmVal) {
	frame := vmUnwindFrame{kind: vmUnwindBind, state: rt.state, slot: slot, previous: rt.state.bindings[slot]}
	if int(slot) < len(rt.bindings) {
		frame.register = rt.bindings[slot]
		rt.bindings[slot] = vmBinding{value: value, set: true}
	} else {
		rt.state.bindings[slot] = rt.output(value)
	}
	if rt.state.capture != nil {
		frame.origin = rt.state.capture.bindings[slot]
		source := rt.program.operandsAt(sourceAddr)
		rt.state.capture.bindings[slot] = source.nativeReadLocation(rt.state.capture)
	}
	rt.unwind = append(rt.unwind, frame)
}

func (rt *vmRuntime) leave(err error) {
	frame := popVMStack(&rt.unwind)
	switch frame.kind {
	case vmUnwindScope, vmUnwindIndex:
		frame.reader.releaseItem(err)
		if frame.kind == vmUnwindIndex {
			closeDocumentIndexScope(frame.slot, rt.state, frame.index)
		}
		rt.state = frame.state
		frame.scope.eval = evaluation{}
		evalPool.Put(frame.scope)
	case vmUnwindBind:
		slot := frame.slot
		if int(slot) < len(rt.bindings) {
			rt.bindings[slot] = frame.register
		}
		frame.state.bindings[slot] = frame.previous
		if frame.state.capture != nil {
			frame.state.capture.bindings[slot] = frame.origin
		}
	case vmUnwindBorrow:
		frame.state.valueReader = frame.borrow
	case vmUnwindIteration:
		frame.reader.releaseItem(err)
		rt.state = frame.state
	case vmUnwindLoop:
		releaseDocumentLoop(popVMStack(&rt.loops))
	}
}

func (rt *vmRuntime) beginObject(fields uint32, canonical, direct bool) {
	if direct && canonical && rt.wire != nil {
		rt.wire.begin(rt.state)
		rt.objects = append(rt.objects, vmObjectFrame{writesWire: true, encoded: 2})
		return
	}
	if direct && canonical && rt.direct != nil && !(rt.direct.isFrameBatch && len(rt.objects) == 0 && len(rt.loops) == 0) && rt.direct.schemaDepth < vmDirectMaxDepth-1 {
		d := rt.direct
		start := d.bytes
		shape := d.forward.container(d.currentSchema(), ObjectType)
		d.writeByte('{')
		d.meterToken(1)
		rt.objects = append(rt.objects, vmObjectFrame{writesDirect: true, object: true, callDepth: uint16(len(rt.calls)), directStart: start, directShape: shape, encoded: 2})
		return
	}
	if rt.tape != nil && canonical {
		rt.objects = append(rt.objects, vmObjectFrame{group: rt.tape.group(), object: true, encoded: 2})
		return
	}
	container := &jsonOutputNode{object: true, hasCanonicalKeys: canonical, hasSortedFields: true}
	if count := min(fields, 4); count != 0 {
		container.fields = make([]jsonOutputField, 0, count)
	}
	rt.objects = append(rt.objects, vmObjectFrame{container: container, encoded: 2})
}

func (rt *vmRuntime) beginArray(size uint32, direct bool) {
	if direct && rt.direct != nil {
		d := rt.direct
		if d.isFrameBatch && len(rt.objects) == 0 && len(rt.loops) == 0 {
			d.batchMeterErr = d.batchMeter.consume(1)
			d.batchBytes = 2
			rt.objects = append(rt.objects, vmObjectFrame{writesDirect: true, isFrameBatchRoot: true, callDepth: uint16(len(rt.calls)), encoded: 2})
			return
		}
		if d.schemaDepth < vmDirectMaxDepth-1 {
			start := d.bytes
			schema := d.currentSchema()
			d.forward.container(schema, ArrayType)
			var itemSchema *wireSchemaPlan
			if schema != nil {
				itemSchema = schema.items
			}
			d.writeByte('[')
			d.meterToken(1)
			rt.objects = append(rt.objects, vmObjectFrame{writesDirect: true, callDepth: uint16(len(rt.calls)), directStart: start, directSchema: itemSchema, encoded: 2})
			return
		}
	}
	if rt.tape != nil {
		rt.objects = append(rt.objects, vmObjectFrame{group: rt.tape.group(), encoded: 2})
		return
	}
	container := &jsonOutputNode{}
	reservePlannedItems(container, int(size))
	rt.objects = append(rt.objects, vmObjectFrame{container: container, encoded: 2})
}

func (rt *vmRuntime) objectField(path, key uint32, register vmVal) error {
	frame := &rt.objects[len(rt.objects)-1]
	if frame.writesDirect {
		if frame.directMarkPending {
			frame.directMarkPending = false
			if register.absent() {
				rt.direct.restoreMark(&frame.directShape)
				return nil
			}
			childSchema := rt.direct.popSchema()
			rt.direct.discardMark()
			field := rt.program.fieldKeys[key]
			frame.logical += len(field.key) + 4 + register.bytes()
			if err := rt.program.checkBuffer(rt.state, path, frame.logical); err != nil {
				return err
			}
			if register.tag() != vmDirect {
				if err := rt.direct.writeValue(register, childSchema, rt.tape, rt.state.cache); err != nil {
					return err
				}
			}
			frame.directCount++
			return nil
		}
		if register.absent() {
			return nil
		}
		field := rt.program.fieldKeys[key]
		frame.logical += len(field.key) + 4 + register.bytes()
		if err := rt.program.checkBuffer(rt.state, path, frame.logical); err != nil {
			return err
		}
		if frame.directCount != 0 {
			rt.direct.writeByte(',')
		}
		rt.direct.writeKey(field)
		rt.direct.meterToken(0)
		childSchema := rt.direct.forward.member(&frame.directShape, field.key)
		if err := rt.direct.writeValue(register, childSchema, rt.tape, rt.state.cache); err != nil {
			return err
		}
		frame.directCount++
		return nil
	}
	if register.absent() {
		return nil
	}
	field := rt.program.fieldKeys[key]
	frame.logical += len(field.key) + 4 + register.bytes()
	if err := rt.program.checkBuffer(rt.state, path, frame.logical); err != nil {
		return err
	}
	if frame.group != 0 {
		register = register.normalized(rt.state.cache)
		frame.encoded += rt.tape.add(frame.group, key, register) + field.keyBytes + 1 + register.bytes()
		return nil
	}
	if frame.writesWire {
		if rt.tape != nil && register.isContainer() {
			rt.wire.fieldTape(field, register, rt.tape)
			return nil
		}
		rt.wire.field(field, rt.planned(register), rt.state)
		return nil
	}
	value := rt.planned(register)
	value = value.normalizeForContainer(rt.state.cache)
	if len(frame.container.directFields()) != 0 {
		frame.encoded++
	}
	frame.encoded += field.keyBytes + 1 + value.bytes
	frame.container.appendDirectField(jsonOutputField{field.key, value.output})
	return nil
}

func (rt *vmRuntime) arrayItem(path uint32, register vmVal) error {
	frame := &rt.objects[len(rt.objects)-1]
	if frame.isFrameBatchRoot {
		d := rt.direct
		if frame.directMarkPending {
			frame.directMarkPending = false
			if register.absent() {
				d.buf = d.buf[:d.frameStart]
				d.meter, d.forward, d.schemaDepth = nil, nil, 0
				frame.logical += 1
				return rt.program.checkBuffer(rt.state, path, frame.logical)
			}
			frame.logical += register.bytes() + 1
			if err := rt.program.checkBuffer(rt.state, path, frame.logical); err != nil {
				return err
			}
			if register.tag() != vmDirect {
				if err := d.writeValue(register, d.frameSchema, rt.tape, rt.state.cache); err != nil {
					return err
				}
			}
			d.endFrame(d.bytes)
			return nil
		}
		frame.logical += register.bytes() + 1
		if err := rt.program.checkBuffer(rt.state, path, frame.logical); err != nil {
			return err
		}
		if !register.absent() {
			d.beginFrame()
			if err := d.writeValue(register, d.frameSchema, rt.tape, rt.state.cache); err != nil {
				return err
			}
			d.endFrame(d.bytes)
		}
		return nil
	}
	if frame.writesDirect {
		if frame.directMarkPending {
			frame.directMarkPending = false
			if register.absent() {
				rt.direct.restoreMark(nil)
				frame.logical += 1
				return rt.program.checkBuffer(rt.state, path, frame.logical)
			}
			itemSchema := rt.direct.popSchema()
			rt.direct.discardMark()
			frame.logical += register.bytes() + 1
			if err := rt.program.checkBuffer(rt.state, path, frame.logical); err != nil {
				return err
			}
			if register.tag() != vmDirect {
				if err := rt.direct.writeValue(register, itemSchema, rt.tape, rt.state.cache); err != nil {
					return err
				}
			}
			frame.directCount++
			return nil
		}
		frame.logical += register.bytes() + 1
		if err := rt.program.checkBuffer(rt.state, path, frame.logical); err != nil {
			return err
		}
		if !register.absent() {
			if frame.directCount != 0 {
				rt.direct.writeByte(',')
			}
			if err := rt.direct.writeValue(register, frame.directSchema, rt.tape, rt.state.cache); err != nil {
				return err
			}
			frame.directCount++
		}
		return nil
	}
	frame.logical += register.bytes() + 1
	if err := rt.program.checkBuffer(rt.state, path, frame.logical); err != nil {
		return err
	}
	if !register.absent() {
		if frame.group != 0 {
			register = register.normalized(rt.state.cache)
			frame.encoded += rt.tape.add(frame.group, 0, register) + register.bytes()
		} else {
			frame.encoded += appendPlannedItem(frame.container, rt.planned(register), rt.state.cache)
		}
	}
	return nil
}

func (rt *vmRuntime) endContainer() vmVal {
	frame := popVMStack(&rt.objects)
	if frame.writesWire {
		rt.wire.end()
		return vmRegister(plannedOutput{bytes: rt.wire.bytes})
	}
	if frame.isFrameBatchRoot {
		d := rt.direct
		if d.batchMeterErr == nil {
			d.batchMeterErr = d.batchMeter.consume(-1)
		}
		return vmDirectValue(d.batchBytes)
	}
	if frame.writesDirect {
		if frame.object {
			rt.direct.forward.closeObject(frame.directShape)
			rt.direct.meterToken(-1)
			rt.direct.writeByte('}')
		} else {
			rt.direct.meterToken(-1)
			rt.direct.writeByte(']')
		}
		return vmDirectValue(rt.direct.bytes - frame.directStart)
	}
	if frame.group != 0 {
		if frame.object {
			return vmContainer(vmObject, frame.group, frame.encoded)
		}
		return vmContainer(vmArray, frame.group, frame.encoded)
	}
	frame.container.encodedBytes = frame.encoded
	output := JSONOutput{node: frame.container}
	if frame.container.object {
	}
	return vmRegister(plannedOutput{output: output, bytes: frame.encoded})
}

func (rt *vmRuntime) addOperand(path uint32, value vmVal) error {
	frame := &rt.assemblers[len(rt.assemblers)-1]
	frame.logical += value.bytes() + 1
	if err := rt.program.checkBuffer(rt.state, path, frame.logical); err != nil {
		return err
	}
	rt.operands = append(rt.operands, value)
	return nil
}

func (rt *vmRuntime) finishOperands(node vm.Entry, first uint32, equal bool) (vmVal, error) {
	frame := popVMStack(&rt.assemblers)
	values := rt.operands[frame.start:]
	defer func() {
		clear(values)
		rt.operands = rt.operands[:frame.start]
	}()
	if equal {
		if rt.state.documentTrace == nil {
			if matched, decided := vmValEqual(values[0], values[1]); decided {
				return vmBoolean(matched), nil
			}
		}
		matched, err := compareObservedPlannedOutputs(rt.output(values[0]), rt.output(values[1]), rt.state.documentTrace, rt.state.engineRegion())
		return vmBoolean(matched), err
	}
	plan := rt.program.unpack(node)
	if plan.op == "all" || plan.op == "any" {
		result := plan.op == "all"
		for _, value := range values {
			matched, err := value.boolValue()
			if err != nil {
				return vmVal{}, err
			}
			if plan.op == "all" {
				result = result && matched
			} else {
				result = result || matched
			}
		}
		return vmBoolean(result), nil
	}
	if plan.op == "join" {
		if joined, handled, err := rt.joinOperands(values, rt.state.budget.limits.BufferBytes); handled || err != nil {
			return joined, err
		}
	}
	if plan.op == "concat" && rt.tape != nil {
		if rt.direct != nil && rt.direct.isFrameBatch && len(rt.objects) == 0 && len(rt.loops) == 0 && len(rt.calls) != 0 && rt.calls[len(rt.calls)-1].directWire {
			if directResult, handled, err := rt.concatDirectFrames(values); handled || err != nil {
				return directResult, err
			}
		}
		return rt.tape.concat(values, rt.state.budget.limits.Nodes, rt.state.cache)
	}
	if plan.op == "merge" && rt.tape != nil {
		if rt.direct != nil && !rt.direct.isFrameBatch && len(rt.objects) == 0 && len(rt.loops) == 0 && len(rt.calls) != 0 && rt.calls[len(rt.calls)-1].directWire {
			if directResult, supported, err := rt.mergeDirect(&plan, values); supported {
				return directResult, err
			}
		}
		if result, supported, err := rt.tape.merge(&plan, values); supported {
			return result, err
		}
	}
	if plan.op == "merge_usage" {
		hasValue := false
		for _, value := range values {
			if !value.absent() {
				hasValue = true
				break
			}
		}
		if !hasValue {
			return vmVal{}, nil
		}
	}
	var local [operandWorkspaceCapacity]plannedOutput
	planned := selectOperandStorage(local[:], len(values))
	for index, value := range values {
		planned[index] = rt.planned(value)
	}
	result, err := finishDocumentOperands(&plan, rt.state, planned, func(index int) string {
		return rt.program.path(rt.program.integerPaths[int(first)+index])
	})
	if err == nil && (plan.op == "merge" || plan.op == "merge_deep") {
	}
	return vmRegister(result), err
}

func (rt *vmRuntime) concatDirectFrames(values []vmVal) (vmVal, bool, error) {
	total := 0
	for _, value := range values {
		switch value.tag() {
		case vmArray:
			total += rt.tape.container(value).count
		case vmSpan:
			if value.raw != "[]" {
				return vmVal{}, false, nil
			}
		default:
			return vmVal{}, false, nil
		}
		if total > rt.state.budget.limits.Nodes {
			return vmVal{}, true, resourceFailure("evaluation", "nodes", rt.state.budget.limits.Nodes, total)
		}
	}
	d := rt.direct
	d.batchMeterErr = d.batchMeter.consume(1)
	d.batchBytes = 2
	for _, value := range values {
		if value.tag() != vmArray {
			continue
		}
		group := rt.tape.container(value)
		for pos := group.first; pos != 0; {
			item := rt.tape.item(pos)
			pos = item.next
			d.beginFrame()
			if err := d.writeValue(item.value, d.frameSchema, rt.tape, rt.state.cache); err != nil {
				return vmVal{}, true, err
			}
			d.endFrame(d.bytes)
		}
	}
	if d.batchMeterErr == nil {
		d.batchMeterErr = d.batchMeter.consume(-1)
	}
	return vmDirectValue(d.batchBytes), true, nil
}

func (rt *vmRuntime) mergeDirect(plan *expressionOperands, values []vmVal) (vmVal, bool, error) {
	tape := rt.tape
	nonEmptyIndex := -1
	nonEmptyCount := 0
	for index, value := range values {
		switch value.tag() {
		case vmObject:
			if tape.container(value).count != 0 {
				nonEmptyIndex = index
				nonEmptyCount++
			}
		case vmSpan:
			if value.raw != "{}" {
				return vmVal{}, false, nil
			}
		default:
			return vmVal{}, false, nil
		}
	}
	d := rt.direct
	start := d.bytes
	schema := d.currentSchema()
	if nonEmptyCount == 0 {
		shape := d.forward.container(schema, ObjectType)
		d.writeByte('{')
		d.meterToken(1)
		d.forward.closeObject(shape)
		d.meterToken(-1)
		d.writeByte('}')
		return vmDirectValue(d.bytes - start), true, nil
	}
	if nonEmptyCount == 1 {
		if err := d.writeTapeContainer(values[nonEmptyIndex], true, schema, tape, rt.state.cache); err != nil {
			return vmVal{}, true, err
		}
		return vmDirectValue(d.bytes - start), true, nil
	}
	var local [16]vmTapeItem
	fields := local[:0]
	for _, value := range values {
		if value.tag() != vmObject {
			continue
		}
		for position := tape.container(value).first; position != 0; {
			item := tape.item(position)
			position = item.next
			index, found := slices.BinarySearchFunc(fields, item.key, func(field vmTapeItem, key uint32) int {
				return strings.Compare(tape.program.fieldKeys[field.key].key, tape.program.fieldKeys[key].key)
			})
			if found {
				switch plan.policy {
				case "reject":
					return vmVal{}, true, fmt.Errorf("%s: conflicting merge field %q", plan.diagnosticPath(), tape.program.fieldKeys[item.key].key)
				case "first":
					continue
				}
				fields[index] = item
			} else {
				fields = slices.Insert(fields, index, item)
			}
		}
	}
	shape := d.forward.container(schema, ObjectType)
	d.writeByte('{')
	d.meterToken(1)
	for index, item := range fields {
		if index > 0 {
			d.writeByte(',')
		}
		field := tape.program.fieldKeys[item.key]
		child := d.forward.member(&shape, field.key)
		d.meterToken(0)
		d.writeKey(field)
		if err := d.writeValue(item.value, child, tape, rt.state.cache); err != nil {
			return vmVal{}, true, err
		}
	}
	d.forward.closeObject(shape)
	d.meterToken(-1)
	d.writeByte('}')
	return vmDirectValue(d.bytes - start), true, nil
}

func (rt *vmRuntime) joinTapeArray(array vmVal, byteLimit int) (vmVal, error) {
	group := rt.tape.container(array)
	if group.count == 0 {
		return vmString(""), nil
	}
	if group.count == 1 {
		item := rt.tape.item(group.first).value
		if item.tag() == vmText {
			if len(item.raw) > byteLimit {
				return vmVal{}, resourceFailure("evaluation", "bytes", byteLimit, len(item.raw))
			}
			return item, nil
		}
		if item.tag() == vmSpan {
			raw := item.raw
			if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && strings.IndexByte(raw, '\\') < 0 {
				if len(raw)-2 > byteLimit {
					return vmVal{}, resourceFailure("evaluation", "bytes", byteLimit, len(raw)-2)
				}
				return item, nil
			}
		}
	}
	var joined strings.Builder
	for pos := group.first; pos != 0; {
		item := rt.tape.item(pos)
		pos = item.next
		text, err := item.value.stringValue()
		if err != nil {
			return vmVal{}, err
		}
		if joined.Len()+len(text) > byteLimit {
			return vmVal{}, resourceFailure("evaluation", "bytes", byteLimit, joined.Len()+len(text))
		}
		joined.WriteString(text)
	}
	return vmString(joined.String()), nil
}

func (rt *vmRuntime) joinOperands(values []vmVal, byteLimit int) (vmVal, bool, error) {
	if len(values) == 0 {
		return vmString(""), true, nil
	}
	if len(values) == 1 {
		item := values[0]
		if item.tag() == vmText {
			if len(item.raw) > byteLimit {
				return vmVal{}, true, resourceFailure("evaluation", "bytes", byteLimit, len(item.raw))
			}
			return item, true, nil
		}
		if item.tag() == vmSpan {
			raw := item.raw
			if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && strings.IndexByte(raw, '\\') < 0 {
				if len(raw)-2 > byteLimit {
					return vmVal{}, true, resourceFailure("evaluation", "bytes", byteLimit, len(raw)-2)
				}
				return item, true, nil
			}
		}
	}
	var joined strings.Builder
	for _, value := range values {
		text, err := value.stringValue()
		if err != nil {
			return vmVal{}, true, err
		}
		if joined.Len()+len(text) > byteLimit {
			return vmVal{}, true, resourceFailure("evaluation", "bytes", byteLimit, joined.Len()+len(text))
		}
		joined.WriteString(text)
	}
	return vmString(joined.String()), true, nil
}
func (rt *vmRuntime) streamEffect(addr uint32, src plannedOutput) (plannedOutput, error) {
	plan := rt.program.operandsAt(addr)
	var res plannedOutput
	var err error
	switch plan.op {
	case "resolve_item":
		res, err = plan.resolveStreamItem(*rt.state, src)
	case "require_disposition":
		res, err = plan.requireStreamDisposition(*rt.state, src)
	case "read_delivered_item":
		res, err = plan.readDeliveredItem(*rt.state, src)
	}
	if err != nil {
		return plannedOutput{}, err
	}
	return res, nil
}
func (rt *vmRuntime) streamEffectOpen(addr uint32, src plannedOutput) (plannedOutput, bool, error) {
	plan := rt.program.operandsAt(addr)
	switch plan.op {
	case "track_array", "track_position", "project_range":
		strKey, err := readPlannedString(src.output)
		if err != nil {
			return plannedOutput{}, false, err
		}
		rt.streams = append(rt.streams, vmStreamFrame{strKey: strKey})
		return plannedOutput{}, true, nil
	case "buffer_text", "buffer_array":
		buf, out, err := plan.openStreamBuffer(*rt.state, src)
		if err != nil {
			return plannedOutput{}, false, err
		}
		if buf == nil {
			return out, false, nil
		}
		rt.streams = append(rt.streams, vmStreamFrame{buffer: buf})
		return plannedOutput{}, true, nil
	default:
		rt.streams = append(rt.streams, vmStreamFrame{key: src.output})
		return plannedOutput{}, true, nil
	}
}

func (rt *vmRuntime) streamEffectClose(addr uint32, val plannedOutput) (plannedOutput, error) {
	sf := popVMStack(&rt.streams)
	plan := rt.program.operandsAt(addr)
	key := plannedOutput{output: sf.key}
	var res plannedOutput
	var err error
	switch plan.op {
	case "track_text":
		res, err = plan.trackStreamText(*rt.state, key, val)
	case "track_tool":
		res, err = plan.trackStreamTool(*rt.state, key, val)
	case "track_array":
		res, err = plan.trackStreamArray(*rt.state, sf.strKey, val)
	case "track_position":
		res, err = plan.trackStreamPosition(*rt.state, sf.strKey, val)
	case "project_range":
		res, err = plan.projectStreamRange(*rt.state, sf.strKey, val)
	case "buffer_text", "buffer_array":
		res, err = plan.finishStreamBuffer(*rt.state, sf.buffer, val)
	case "resume_text":
		res, err = plan.resumeDeliveredText(*rt.state, key, val)
	case "resume_tool":
		res, err = plan.resumeDeliveredTool(*rt.state, key, val)
	}
	if err != nil {
		return plannedOutput{}, err
	}
	return res, nil
}

// --- vm_direct.go ---

const (
	vmDirectMaxDepth = 32
	vmDirectMaxMarks = 32
	vmDirectScratch  = 16 << 10
)

type vmDirectMark struct {
	bufLen       int
	bytes        int
	overflowed   bool
	meterNodes   int
	meterDepth   int
	meterMaxDep  int
	meterErr     error
	forwardValid bool
	forwardSteps uint
	parentSeen   uint64
	schemaDepth  int
	frameStable  bool
}

type vmDirectFrame struct {
	start       int
	end         int
	bytes       int
	meter       valueTokenMeter
	meterErr    error
	forward     wireForwardCheck
	frameStable bool
}

// vmDirectWriter streams JSON output directly into a flat []byte buffer during
// VM execution, fusing byte serialization, token/depth metering, and forward
// wire-schema validation into a single pass without intermediate vmTape trees.
type vmDirectWriter struct {
	ctx         context.Context
	buf         []byte
	scratch     []byte
	reserve     int
	bufInit     bool
	bytes       int
	limit       int
	overflowed  bool
	meter       *valueTokenMeter
	meterErr    error
	forward     *wireForwardCheck
	cache       *semanticCache
	frameStable bool
	reusable    bool

	schemas     [vmDirectMaxDepth]*wireSchemaPlan
	schemaDepth int
	marks       [vmDirectMaxMarks]vmDirectMark
	markDepth   int

	// Frame-batch mode for EncodeEvent: top-level array items write individual
	// wire frames into buf while tracking outer batch metering and per-frame
	// wire proofs.
	isFrameBatch  bool
	batchMeter    valueTokenMeter
	batchMeterErr error
	batchBytes    int
	batchLimits   Limits
	frameSchema   *wireSchemaPlan
	frameMeter    valueTokenMeter
	frameForward  wireForwardCheck
	frameStart    int
	frames        []vmDirectFrame
	framesInline  [4]vmDirectFrame
}

func (d *vmDirectWriter) initSingle(ctx context.Context, scratch []byte, reserve int, meter *valueTokenMeter, schema *wireSchemaPlan, cache *semanticCache) {
	d.ctx = context.WithoutCancel(ctx)
	d.limit = meter.limits.BufferBytes
	d.meter = meter
	d.cache = cache
	d.frameStable = true
	if schema != nil {
		d.frameForward = wireForwardCheck{schema: schema, traversal: wireSchemaTraversal{ctx: ctx}, valid: true}
		d.forward = &d.frameForward
	}
	d.schemas[0] = schema
	d.schemaDepth = 1
	d.scratch = scratch
	d.reserve = reserve
	d.buf = nil
	d.bufInit = false
	d.reusable = reserve <= vmDirectScratch
}

func (d *vmDirectWriter) ensureBuf() {
	if d.bufInit {
		return
	}
	d.bufInit = true
	reserve := d.reserve
	if reserve > vmDirectScratch {
		if d.limit != 0 && reserve > d.limit {
			reserve = 0
		}
		if reserve > 0 {
			d.buf = make([]byte, 0, reserve)
		}
		d.reusable = false
		return
	}
	d.buf = d.scratch[:0]
	if reserve > 0 && cap(d.buf) < reserve {
		d.buf = slices.Grow(d.buf, reserve)
	}
	d.reusable = true
}

func (d *vmDirectWriter) initFrameBatch(ctx context.Context, scratch []byte, limits Limits, schema *wireSchemaPlan, cache *semanticCache) {
	d.ctx = context.WithoutCancel(ctx)
	d.isFrameBatch = true
	d.batchLimits = limits
	d.batchMeter = valueTokenMeter{limits: limits, domain: "mapping_output"}
	d.frameSchema = schema
	d.cache = cache
	d.buf = scratch[:0]
	d.bufInit = true
	d.reusable = true
	d.frames = d.framesInline[:0]
}

func (d *vmDirectWriter) beginFrame() {
	d.frameStart = len(d.buf)
	d.bytes = 0
	d.limit = d.batchLimits.BufferBytes
	d.overflowed = false
	d.frameStable = true
	d.meterErr = nil
	d.frameMeter = valueTokenMeter{limits: d.batchLimits, domain: "wire"}
	d.meter = &d.frameMeter
	if d.frameSchema != nil {
		d.frameForward = wireForwardCheck{schema: d.frameSchema, traversal: wireSchemaTraversal{ctx: d.ctx}, valid: true}
		d.forward = &d.frameForward
	} else {
		d.forward = nil
	}
	d.schemas[0] = d.frameSchema
	d.schemaDepth = 1
}

func (d *vmDirectWriter) endFrame(frameBytes int) {
	end := len(d.buf)
	frame := vmDirectFrame{
		start:       d.frameStart,
		end:         end,
		bytes:       frameBytes,
		meterErr:    d.meterErr,
		frameStable: d.frameStable,
	}
	if d.meter != nil {
		frame.meter = *d.meter
	}
	if d.forward != nil {
		frame.forward = *d.forward
	}
	d.frames = append(d.frames, frame)
	if d.batchMeterErr == nil && d.meter != nil {
		// Propagate frame token counts into outer batch meter (depth+1 inside outer array).
		d.batchMeter.nodes += d.meter.nodes
		if d.batchMeter.nodes > d.batchMeter.limits.Nodes {
			d.batchMeterErr = resourceFailure(d.batchMeter.domain, "nodes", d.batchMeter.limits.Nodes, d.batchMeter.nodes)
		} else if d.batchMeter.depth+d.meter.maxDepth > d.batchMeter.limits.Depth {
			d.batchMeterErr = resourceFailure(d.batchMeter.domain, "depth", d.batchMeter.limits.Depth, d.batchMeter.depth+d.meter.maxDepth)
		} else if d.batchMeter.depth+d.meter.maxDepth > d.batchMeter.maxDepth {
			d.batchMeter.maxDepth = d.batchMeter.depth + d.meter.maxDepth
		}
	}
	if len(d.frames) > 1 {
		d.batchBytes++
	}
	d.batchBytes += frameBytes
	d.meter = nil
	d.forward = nil
	d.schemaDepth = 0
}

func (d *vmDirectWriter) currentSchema() *wireSchemaPlan {
	if d.schemaDepth == 0 {
		return nil
	}
	return d.schemas[d.schemaDepth-1]
}

func (d *vmDirectWriter) pushSchema(schema *wireSchemaPlan) {
	d.schemas[d.schemaDepth] = schema
	d.schemaDepth++
}

func (d *vmDirectWriter) popSchema() *wireSchemaPlan {
	d.schemaDepth--
	return d.schemas[d.schemaDepth]
}

func (d *vmDirectWriter) saveMark(shape *wireForwardObject) {
	mark := vmDirectMark{
		bufLen:      len(d.buf),
		bytes:       d.bytes,
		overflowed:  d.overflowed,
		meterErr:    d.meterErr,
		schemaDepth: d.schemaDepth,
		frameStable: d.frameStable,
	}
	if d.meter != nil {
		mark.meterNodes = d.meter.nodes
		mark.meterDepth = d.meter.depth
		mark.meterMaxDep = d.meter.maxDepth
	}
	if d.forward != nil {
		mark.forwardValid = d.forward.valid
		mark.forwardSteps = d.forward.traversal.steps
	}
	if shape != nil {
		mark.parentSeen = shape.seen
	}
	d.marks[d.markDepth] = mark
	d.markDepth++
}

func (d *vmDirectWriter) restoreMark(shape *wireForwardObject) {
	d.markDepth--
	mark := d.marks[d.markDepth]
	d.buf = d.buf[:mark.bufLen]
	d.bytes = mark.bytes
	d.overflowed = mark.overflowed
	d.meterErr = mark.meterErr
	d.schemaDepth = mark.schemaDepth
	d.frameStable = mark.frameStable
	if d.meter != nil {
		d.meter.nodes = mark.meterNodes
		d.meter.depth = mark.meterDepth
		d.meter.maxDepth = mark.meterMaxDep
	}
	if d.forward != nil {
		d.forward.valid = mark.forwardValid
		d.forward.traversal.steps = mark.forwardSteps
	}
	if shape != nil {
		shape.seen = mark.parentSeen
	}
}

func (d *vmDirectWriter) discardMark() {
	d.markDepth--
}

func (d *vmDirectWriter) writeByte(b byte) {
	d.bytes++
	if !d.overflowed {
		if d.limit != 0 && d.bytes > d.limit {
			d.overflowed = true
			return
		}
		if !d.bufInit {
			d.ensureBuf()
		}
		d.buf = append(d.buf, b)
	}
}

func (d *vmDirectWriter) writeString(s string) {
	d.bytes += len(s)
	if !d.overflowed {
		if d.limit != 0 && d.bytes > d.limit {
			d.overflowed = true
			return
		}
		if !d.bufInit {
			d.ensureBuf()
		}
		d.buf = append(d.buf, s...)
	}
}

func (d *vmDirectWriter) writeKey(field documentFieldOperands) {
	if field.quotedKeyColon != "" {
		d.writeString(field.quotedKeyColon)
		return
	}
	d.writeString(StringValue(field.key).raw)
	d.writeByte(':')
}

func (d *vmDirectWriter) meterToken(delta int) {
	if d.meter == nil || d.meterErr != nil {
		return
	}
	d.meterErr = d.meter.consume(delta)
}

func (d *vmDirectWriter) finishString(tape *vmTape) string {
	if d.reusable {
		s := string(d.buf)
		if cap(d.buf) <= vmDirectScratch {
			tape.buffer = d.buf[:0]
		} else {
			tape.buffer = nil
		}
		return s
	}
	// Exclusive non-reusable buffer: avoid copying multi-MiB payloads when
	// capacity is close to length; otherwise copy into an exact-sized string.
	if cap(d.buf)-len(d.buf) <= max(len(d.buf)/4, 64<<10) {
		return unsafe.String(unsafe.SliceData(d.buf), len(d.buf))
	}
	return string(d.buf)
}

func (d *vmDirectWriter) writeValue(value vmVal, schema *wireSchemaPlan, tape *vmTape, cache *semanticCache) error {
	switch value.tag() {
	case vmText:
		return d.writeText(value, schema)
	case vmInteger:
		return d.writeInteger(value, schema)
	case vmTrue:
		d.writeString("true")
		d.checkScalarMeta("true", BooleanType, schema)
		return nil
	case vmFalse:
		d.writeString("false")
		d.checkScalarMeta("false", BooleanType, schema)
		return nil
	case vmNull:
		d.writeString("null")
		d.checkNullMeta(schema)
		return nil
	case vmSpan:
		return d.writeSpan(value, schema, cache)
	case vmObject:
		return d.writeTapeContainer(value, true, schema, tape, cache)
	case vmArray:
		return d.writeTapeContainer(value, false, schema, tape, cache)
	case vmCore:
		return d.writeJSONOutput(tape.coreOutput(value), schema, cache)
	case vmTree:
		return d.writeJSONOutput(value.scalarOutput(), schema, cache)
	case vmDirect:
		return nil
	default:
		return d.writeJSONOutput(value.scalarOutput(), schema, cache)
	}
}

func (d *vmDirectWriter) writeText(value vmVal, schema *wireSchemaPlan) error {
	validUTF8 := utf8.ValidString(value.raw)
	var raw string
	if !d.overflowed && validUTF8 {
		if !d.bufInit {
			d.ensureBuf()
		}
		start := len(d.buf)
		if plainJSONString(value.raw) {
			need := len(value.raw) + 2
			if d.limit != 0 && need > d.limit-d.bytes {
				d.bytes += need
				d.overflowed = true
			} else {
				d.buf = append(d.buf, '"')
				d.buf = append(d.buf, value.raw...)
				d.buf = append(d.buf, '"')
				d.bytes += need
				raw = unsafe.String(unsafe.SliceData(d.buf[start:]), need)
			}
		} else {
			if d.limit != 0 && value.bytes() > d.limit-d.bytes {
				d.bytes += value.bytes()
				d.overflowed = true
			} else {
				d.buf = appendVMString(d.buf, value.raw)
				written := len(d.buf) - start
				d.bytes += written
				raw = unsafe.String(unsafe.SliceData(d.buf[start:]), written)
			}
		}
	} else {
		raw = value.scalarOutput().value.raw
		d.writeString(raw)
		validUTF8 = true
	}
	if d.meterErr == nil {
		d.meterToken(0)
		if d.meterErr == nil {
			if check := d.forward; check != nil && check.valid {
				if schema != nil {
					if len(schema.enum) == 0 && (schema.kind == AnyType || schema.kind == StringType) && validUTF8 {
						// Plain valid UTF-8 string satisfies StringType/AnyType.
					} else if raw != "" {
						check.value(schema, raw, nil, EngineRegion{})
					} else {
						check.valid = false
					}
				}
				if check.valid && check.traversal.advance() != nil {
					check.valid = false
				}
			}
		}
	}
	return nil
}

func (d *vmDirectWriter) writeInteger(value vmVal, schema *wireSchemaPlan) error {
	var local [24]byte
	digits := strconv.AppendInt(local[:0], int64(value.word)>>9, 10)
	var raw string
	if !d.overflowed {
		if d.limit != 0 && len(digits) > d.limit-d.bytes {
			d.bytes += len(digits)
			d.overflowed = true
		} else {
			if !d.bufInit {
				d.ensureBuf()
			}
			start := len(d.buf)
			d.buf = append(d.buf, digits...)
			d.bytes += len(digits)
			raw = unsafe.String(unsafe.SliceData(d.buf[start:]), len(digits))
		}
	} else {
		d.bytes += len(digits)
	}
	if d.meterErr == nil {
		d.meterToken(0)
		if d.meterErr == nil {
			if check := d.forward; check != nil && check.valid {
				if schema != nil {
					if len(schema.enum) == 0 && (schema.kind == AnyType || schema.kind == IntegerType || schema.kind == NumberType) {
						// Exact int64 satisfies IntegerType/NumberType/AnyType.
					} else if raw != "" {
						check.value(schema, raw, nil, EngineRegion{})
					} else {
						check.valid = false
					}
				}
				if check.valid && check.traversal.advance() != nil {
					check.valid = false
				}
			}
		}
	}
	return nil
}

func (d *vmDirectWriter) checkScalarMeta(raw string, kind JSONType, schema *wireSchemaPlan) {
	if d.meterErr != nil {
		return
	}
	d.meterToken(0)
	if d.meterErr != nil {
		return
	}
	if check := d.forward; check != nil && check.valid {
		if schema != nil {
			if len(schema.enum) == 0 && (schema.kind == AnyType || schema.kind == kind) {
				// Exact type match.
			} else {
				check.value(schema, raw, nil, EngineRegion{})
			}
		}
		if check.valid && check.traversal.advance() != nil {
			check.valid = false
		}
	}
}

func (d *vmDirectWriter) checkNullMeta(schema *wireSchemaPlan) {
	if d.meterErr != nil {
		return
	}
	d.meterToken(0)
	if d.meterErr != nil {
		return
	}
	if check := d.forward; check != nil && check.valid {
		if schema != nil {
			if len(schema.enum) == 0 && (schema.kind == AnyType || schema.kind == NullType || schema.nullable) {
				// Null accepted.
			} else {
				check.value(schema, "null", nil, EngineRegion{})
			}
		}
		if check.valid && check.traversal.advance() != nil {
			check.valid = false
		}
	}
}

func (d *vmDirectWriter) writeSpan(value vmVal, schema *wireSchemaPlan, cache *semanticCache) error {
	useCache := cache
	if useCache == nil {
		useCache = d.cache
	}
	raw, stable := useCache.normalizeObserved(Value{raw: value.raw}, nil, EngineRegion{})
	if !stable {
		d.frameStable = false
	}
	d.writeString(raw)
	if d.meterErr != nil {
		return nil
	}
	// Fast path for large cached string spans (e.g. 2 MiB base64 in image2).
	if useCache != nil && len(raw) >= semanticCacheMinBytes && len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		if entry, ok := useCache.lookup(Value{raw: raw}); ok && entry.hasMetrics && entry.metrics.nodes == 1 && entry.metrics.depth == 0 && entry.stable {
			d.meterToken(0)
			if d.meterErr != nil {
				return nil
			}
			if check := d.forward; check != nil && check.valid {
				if schema != nil && (len(schema.enum) != 0 || (schema.kind != AnyType && schema.kind != StringType)) {
					check.value(schema, raw, nil, EngineRegion{})
				}
				if check.valid && check.traversal.advance() != nil {
					check.valid = false
				}
			}
			return nil
		}
	}
	// Fast path for small single-token scalars (strings/numbers/booleans/null).
	if len(raw) > 0 && raw[0] != '{' && raw[0] != '[' {
		if raw[0] == '"' && len(raw) >= 2 && raw[len(raw)-1] == '"' && jsonStringEnd(raw, 0) == len(raw) {
			d.meterToken(0)
			if d.meterErr != nil {
				return nil
			}
			if check := d.forward; check != nil && check.valid {
				if schema != nil {
					if len(schema.enum) == 0 && (schema.kind == AnyType || schema.kind == StringType) && utf8.ValidString(raw) {
						// Valid JSON string.
					} else {
						check.value(schema, raw, nil, EngineRegion{})
					}
				}
				if check.valid && check.traversal.advance() != nil {
					check.valid = false
				}
			}
			return nil
		}
	}
	parts := jsonOutputParts{meter: d.meter, meterErr: d.meterErr, forward: d.forward, cache: useCache, frameStable: d.frameStable}
	parts.scanSpan(raw, schema, nil)
	d.meterErr = parts.meterErr
	d.frameStable = parts.frameStable
	return nil
}

func (d *vmDirectWriter) writeTapeContainer(value vmVal, isObject bool, schema *wireSchemaPlan, tape *vmTape, cache *semanticCache) error {
	open, close, kind := byte('['), byte(']'), ArrayType
	if isObject {
		open, close, kind = '{', '}', ObjectType
	}
	shape := d.forward.container(schema, kind)
	d.writeByte(open)
	d.meterToken(1)
	group := tape.container(value)
	for position := group.first; position != 0; {
		item := tape.item(position)
		if position != group.first {
			d.writeByte(',')
		}
		var child *wireSchemaPlan
		if isObject {
			field := tape.program.fieldKeys[item.key]
			child = d.forward.member(&shape, field.key)
			d.meterToken(0)
			d.writeKey(field)
		} else if schema != nil {
			child = schema.items
		}
		if err := d.writeValue(item.value, child, tape, cache); err != nil {
			return err
		}
		position = item.next
	}
	if isObject {
		d.forward.closeObject(shape)
	}
	d.meterToken(-1)
	d.writeByte(close)
	return nil
}

func (d *vmDirectWriter) writeJSONOutput(output JSONOutput, schema *wireSchemaPlan, cache *semanticCache) error {
	if output.node == nil {
		if output.value.IsZero() {
			return nil
		}
		return d.writeValue(vmRegister(plannedOutput{output: output, bytes: len(output.value.raw)}), schema, nil, cache)
	}
	node := output.node
	if node.object {
		shape := d.forward.container(schema, ObjectType)
		d.writeByte('{')
		d.meterToken(1)
		count := node.fieldCount()
		for index := range count {
			field := node.fieldAt(index)
			if index > 0 {
				d.writeByte(',')
			}
			child := d.forward.member(&shape, field.key)
			d.meterToken(0)
			if plainJSONString(field.key) {
				d.writeByte('"')
				d.writeString(field.key)
				d.writeString(`":`)
			} else {
				d.writeString(StringValue(field.key).raw)
				d.writeByte(':')
			}
			if err := d.writeJSONOutput(field.value, child, cache); err != nil {
				return err
			}
		}
		d.forward.closeObject(shape)
		d.meterToken(-1)
		d.writeByte('}')
		return nil
	}
	d.forward.container(schema, ArrayType)
	var itemSchema *wireSchemaPlan
	if schema != nil {
		itemSchema = schema.items
	}
	d.writeByte('[')
	d.meterToken(1)
	count := node.itemCount()
	for index := range count {
		if index > 0 {
			d.writeByte(',')
		}
		if err := d.writeJSONOutput(node.itemAt(index), itemSchema, cache); err != nil {
			return err
		}
	}
	d.meterToken(-1)
	d.writeByte(']')
	return nil
}

// --- vm_exec.go ---

func (rt *vmRuntime) call(addr, returnPC uint32, register uint8, direct bool) uint32 {
	rt.calls = append(rt.calls, vmCallFrame{addr: addr, returnPC: returnPC, returnReg: register, directWire: direct})
	return rt.program.bytecode.Entries[addr].PC
}

func (rt *vmRuntime) callRegion(addr, returnPC uint32, register uint8, direct bool) uint32 {
	var slot uint8
	if replay := rt.state.nativeRegions; replay != nil && rt.state == rt.rootState && !direct {
		var result plannedOutput
		var hit bool
		slot, result, hit = replay.enter(addr, rt.state)
		if hit {
			rt.calls[len(rt.calls)-1].regs[register] = vmRegister(result)
			return returnPC
		}
	}
	next := rt.call(addr, returnPC, register, direct)
	rt.calls[len(rt.calls)-1].nativeSlot = slot
	return next
}

func (rt *vmRuntime) run(pc uint32) (vmVal, error) {
	bytecode := &rt.program.bytecode
	code := bytecode.Code
	noWide := !bytecode.HasWide()
	entries := bytecode.Entries
	fast := !rt.observed
	for {
		var ins vm.Instr
		if noWide {
			word := code[pc]
			ins = vm.Instr{Op: vm.Opcode(word & 127), A: uint8(word>>7) & 3, B: uint8(word>>9) & 3, K: word >> 11}
		} else {
			ins = bytecode.Instruction(pc)
		}
		pc++
		frame := &rt.calls[len(rt.calls)-1]
		addr := frame.addr
		regs := &frame.regs
		node := entries[addr]
		state := rt.state
		var err error
		switch ins.Op {
		case vm.OpReturn:
			goto returned
		case vm.OpLeafCall:
			if fast {
				regs[ins.A], err = rt.inlineLeaf(ins.K, false)
				if err != nil {
					return vmVal{}, err
				}
			} else {
				pc = rt.callRegion(ins.K, pc, ins.A, ins.B != 0 && frame.directWire)
			}
		case vm.OpCallEqualLeaves, vm.OpEqualLeavesBranch, vm.OpCallNotEqualLeaves, vm.OpNotEqualLeavesBranch:
			isNot := ins.Op == vm.OpCallNotEqualLeaves || ins.Op == vm.OpNotEqualLeavesBranch
			steps := 3
			if isNot {
				steps = 4
			}
			if fast && (state.nativeRegions == nil || state != rt.rootState) &&
				!rt.firstCharge && state.budget.limits.BufferBytes >= 5 && state.budget.prechargeStraightLine(steps) {
				eqAddr := ins.K
				if isNot {
					notPC := entries[ins.K].PC
					eqAddr = bytecode.Instruction(notPC + 1).K
				}
				eqNode := entries[eqAddr]
				eqPC := eqNode.PC
				var res vmVal
				res, err = rt.compareLeafPairCharged(eqNode, bytecode.Instruction(eqPC+3).K, bytecode.Instruction(eqPC+5).K, true)
				if err != nil {
					return vmVal{}, locateMappingError(rt.program.pathText(eqNode.Path), err)
				}
				if isNot {
					res = vmBoolean(res.tag() == vmFalse)
				}
				regs[ins.A] = res
				if ins.Op == vm.OpEqualLeavesBranch || ins.Op == vm.OpNotEqualLeavesBranch {
					var target uint32
					if noWide {
						target = code[pc] >> 11
					} else {
						target = bytecode.Instruction(pc).K
					}
					pc++
					if res.tag() == vmFalse {
						pc = target
					}
				}
				break
			}
			pc = rt.callRegion(ins.K, pc, ins.A, ins.B != 0 && frame.directWire)
		case vm.OpCallLeafExists, vm.OpCallLeafPresent, vm.OpLeafExistsBranch, vm.OpLeafPresentBranch:
			if fast && (state.nativeRegions == nil || state != rt.rootState) &&
				!rt.firstCharge && state.budget.limits.BufferBytes >= 5 && state.budget.prechargeStraightLine(2) {
				presNode := entries[ins.K]
				presPC := presNode.PC
				var leafAddr uint32
				borrowed := bytecode.Instruction(presPC+1).Op == vm.OpBorrowEnter
				if borrowed {
					leafAddr = bytecode.Instruction(presPC + 2).K
				} else {
					leafAddr = bytecode.Instruction(presPC + 1).K
				}
				var savedReader *valueReader
				if borrowed {
					savedReader = state.valueReader
					state.valueReader = &scalarInputReader
				}
				var val vmVal
				val, err = rt.inlineLeaf(leafAddr, true)
				if borrowed {
					state.valueReader = savedReader
				}
				if err != nil {
					return vmVal{}, locateMappingError(rt.program.pathText(presNode.Path), err)
				}
				var matched bool
				if ins.Op == vm.OpCallLeafExists || ins.Op == vm.OpLeafExistsBranch {
					matched = !val.absent()
				} else {
					isNull := val.tag() == vmNull || val.tag() == vmSpan && (Value{raw: val.raw}).IsNull()
					matched = !val.absent() && !isNull
				}
				regs[ins.A] = vmBoolean(matched)
				if ins.Op == vm.OpLeafExistsBranch || ins.Op == vm.OpLeafPresentBranch {
					var target uint32
					if noWide {
						target = code[pc] >> 11
					} else {
						target = bytecode.Instruction(pc).K
					}
					pc++
					if !matched {
						pc = target
					}
				}
				break
			}
			pc = rt.callRegion(ins.K, pc, ins.A, ins.B != 0 && frame.directWire)
		case vm.OpCall:
			if fast {
				direct := ins.B != 0 && frame.directWire
				if !direct && rt.direct != nil && len(rt.objects) != 0 {
					obj := &rt.objects[len(rt.objects)-1]
					if obj.writesDirect && int(obj.callDepth) == len(rt.calls) {
						next := bytecode.Instruction(pc)
						if obj.isFrameBatchRoot {
							if next.Op == vm.OpArrayItem {
								rt.direct.beginFrame()
								obj.directMarkPending = true
								direct = true
							}
						} else if rt.direct.markDepth < vmDirectMaxMarks-1 && rt.direct.schemaDepth < vmDirectMaxDepth-1 {
							if next.Op == vm.OpObjectField && len(obj.directShape.extra) == 0 {
								field := rt.program.fieldKeys[next.K]
								rt.direct.saveMark(&obj.directShape)
								if obj.directCount != 0 {
									rt.direct.writeByte(',')
								}
								rt.direct.writeKey(field)
								rt.direct.meterToken(0)
								rt.direct.pushSchema(rt.direct.forward.member(&obj.directShape, field.key))
								obj.directMarkPending = true
								direct = true
							} else if next.Op == vm.OpArrayItem {
								rt.direct.saveMark(nil)
								if obj.directCount != 0 {
									rt.direct.writeByte(',')
								}
								rt.direct.pushSchema(obj.directSchema)
								obj.directMarkPending = true
								direct = true
							}
						}
					}
				}
				if replay := state.nativeRegions; replay != nil && state == rt.rootState {
					if !direct {
						pc = rt.callRegion(ins.K, pc, ins.A, false)
					} else if !replay.isBaseline && rt.direct != nil {
						slot, _, _ := replay.enter(ins.K, state)
						pc = rt.call(ins.K, pc, ins.A, true)
						if slot != 0 {
							d := rt.direct
							top := &rt.calls[len(rt.calls)-1]
							top.nativeSlot = slot
							top.nativeDirect = true
							nd := vmNativeDirectFrame{
								directStart:  len(d.buf),
								directSchema: d.currentSchema(),
							}
							if d.meter != nil {
								nd.directMeterNodes = d.meter.nodes
								nd.directMeterDepth = d.meter.depth
								nd.directMeterMaxDepth = d.meter.maxDepth
								d.meter.maxDepth = d.meter.depth
							}
							if d.forward != nil {
								nd.directForwardValid = d.forward.valid
								nd.directForwardSteps = d.forward.traversal.steps
							}
							rt.nativeDirects = append(rt.nativeDirects, nd)
						}
					} else {
						pc = rt.call(ins.K, pc, ins.A, direct)
					}
				} else {
					pc = rt.call(ins.K, pc, ins.A, direct)
				}
			} else {
				pc = rt.callRegion(ins.K, pc, ins.A, ins.B != 0 && frame.directWire)
			}
		case vm.OpChargeEntry:
			err = rt.charge()
		case vm.OpChargeLeaf:
			if !fast || rt.firstCharge || !state.budget.prechargeStraightLine(2) {
				err = rt.charge()
				break
			}
			call := bytecode.Instruction(pc)
			pc++
			regs[call.A], err = rt.inlineLeaf(call.K, true)
			if err != nil {
				return vmVal{}, err
			}
		case vm.OpLeafField, vm.OpLeafItem, vm.OpLeafBranch:
			if !fast {
				pc = rt.callRegion(ins.K, pc, ins.A, ins.B != 0 && frame.directWire)
				break
			}
			var value vmVal
			value, err = rt.inlineLeaf(ins.K, false)
			if err != nil {
				return vmVal{}, err
			}
			regs[ins.A] = value
			next := bytecode.Instruction(pc)
			pc++
			switch ins.Op {
			case vm.OpLeafField:
				err = rt.objectField(node.Path, next.K, value)
			case vm.OpLeafItem:
				err = rt.arrayItem(node.Path, value)
			case vm.OpLeafBranch:
				var matched bool
				matched, err = value.boolValue()
				if err != nil {
					err = fmt.Errorf("%s/when: %w", rt.program.pathText(node.Path), err)
				} else if !matched {
					pc = next.K
				}
			}
		case vm.OpLoadConst, vm.OpLoadOmit, vm.OpRead:
			regs[0], err = rt.leafRegister(ins, node)
			if err == nil {
				goto returned
			}
		case vm.OpCheckResult:
			err = rt.program.checkBuffer(state, node.Path, regs[0].bytes())
		case vm.OpJump:
			pc = ins.K
		case vm.OpJumpIfFalse:
			var matched bool
			matched, err = regs[ins.B].boolValue()
			if err != nil {
				err = fmt.Errorf("%s/when: %w", rt.program.pathText(node.Path), err)
			} else if !matched {
				pc = ins.K
			}
		case vm.OpChoose:
			var key string
			key, err = regs[ins.B].stringValue()
			if err != nil {
				err = fmt.Errorf("%s/source: %w", rt.program.pathText(node.Path), err)
				break
			}
			table := &bytecode.Choose[ins.K]
			target := table.Default
			choices := bytecode.Choices[table.Choices.Start:table.Choices.End]
			if index, found := slices.BinarySearchFunc(choices, key, func(choice vm.Choice, key string) int {
				return strings.Compare(bytecode.Texts[choice.Key], key)
			}); found {
				target = choices[index].Target
			}
			if target == 0 {
				err = fmt.Errorf("%s/cases: no branch for discriminator", rt.program.pathText(node.Path))
			} else {
				pc = rt.call(target, pc, ins.A, frame.directWire)
			}
		case vm.OpEnum:
			var key string
			key, err = regs[ins.B].stringValue()
			if err != nil {
				break
			}
			if value, found := rt.program.details[rt.program.entryOperands(node).detail-1].values[key]; found {
				regs[ins.A] = vmRegister(plannedLeaf(value))
				pc = ins.K
			} else if node.Flags()&documentEnumDefault == 0 {
				err = fmt.Errorf("%s/values: enum value is unmapped", rt.program.pathText(node.Path))
			}
		case vm.OpBindEnter:
			rt.bind(rt.program.entryOperands(node).slot, ins.K, regs[ins.B])
		case vm.OpBindExit, vm.OpBorrowExit, vm.OpInputExit, vm.OpIndexExit, vm.OpVisitExit:
			rt.leave(nil)
		case vm.OpBorrowEnter, vm.OpEqualLeaves:
			if fast && ins.Op == vm.OpEqualLeaves {
				regs[0], err = rt.compareLeafPair(node, bytecode.Instruction(pc+1).K, bytecode.Instruction(pc+3).K)
				pc += 7
				break
			}
			rt.unwind = append(rt.unwind, vmUnwindFrame{kind: vmUnwindBorrow, state: state, borrow: state.valueReader})
			state.valueReader = &scalarInputReader
		case vm.OpInputEnter, vm.OpVisitEnter:
			scope := rt.program.scopes[ins.K]
			source := rt.program.operandsAt(scope.source)
			body := entries[scope.body]
			var child evaluation
			var reader *planObjectReader
			if ins.Op == vm.OpInputEnter {
				value := regs[ins.B]
				if value.isContainer() || value.tag() == vmCore {
					child = scopeDocumentInput(&source, *state, JSONOutput{})
					child.scopedRegister = value
				} else {
					child, reader, err = enterDocumentInputScope(&source, body.RootReads(), *state, rt.output(value))
				}
			} else {
				child, reader, err = openDocumentVisit(&source, scope.body, body.ItemReads(), *state, rt.output(regs[ins.B]))
			}
			if err == nil {
				rt.enterScope(0, vmUnwindScope, child, reader, nil)
			}
		case vm.OpIndexEnter:
			auxiliary := rt.program.entryOperands(node)
			child, previous := openDocumentIndexScope(ins.K, auxiliary.operand, rt.program.details[auxiliary.detail-1].policy, *state)
			rt.enterScope(ins.K, vmUnwindIndex, child, nil, previous)
		case vm.OpSkipIfNativeDisabled:
			if state.capture == nil || state.capture.isNativeDisabled {
				pc = ins.K
			}
		case vm.OpRequireNativeTarget:
			if state.native == nil {
				err = fmt.Errorf("native target is not bound")
			}
		case vm.OpQueryRequestObject:
			if state.coreRequest != nil {
				source := rt.program.operandsAt(rt.program.entryOperands(node).operand)
				value, readErr := queryDocumentRequestObject(rt.program.operation(node), &source, *state)
				regs[0], err = vmRegister(value), readErr
				pc = ins.K
			}
		case vm.OpExists, vm.OpPresent:
			value := regs[ins.B]
			isNull := value.tag() == vmNull || value.tag() == vmSpan && (Value{raw: value.raw}).IsNull()
			regs[ins.A] = vmBoolean(!value.absent() && (ins.Op == vm.OpExists || !isNull))
		case vm.OpNot:
			var matched bool
			matched, err = regs[ins.B].boolValue()
			regs[ins.A] = vmBoolean(!matched)
		case vm.OpLength:
			var size int
			value := regs[ins.B]
			if value.tag() == vmArray {
				size = rt.tape.container(value).count
			} else {
				size, err = countPlannedArray(rt.output(value))
			}
			regs[ins.A] = vmInt(int64(size))
		case vm.OpObjectBegin:
			rt.beginObject(ins.K, node.Flags()&documentCanonicalFields != 0, frame.directWire)
		case vm.OpObjectField:
			err = rt.objectField(node.Path, ins.K, regs[ins.B])
		case vm.OpArrayBegin:
			rt.beginArray(ins.K, frame.directWire)
		case vm.OpArrayItem:
			err = rt.arrayItem(node.Path, regs[ins.B])
		case vm.OpObjectEnd, vm.OpArrayEnd:
			regs[ins.A] = rt.endContainer()
		case vm.OpLoopBegin:
			var loop *documentLoopState
			var loopDirect *vmDirectWriter
			if frame.directWire && rt.direct != nil && !(rt.direct.isFrameBatch && len(rt.objects) == 0 && len(rt.loops) == 0) && rt.direct.schemaDepth < vmDirectMaxDepth-1 {
				loopDirect = rt.direct
			}
			loop, err = rt.program.openLoop(node, rt.program.scopes[ins.K], *state, regs[ins.B], rt.tape, loopDirect)
			if err == nil {
				rt.loops = append(rt.loops, loop)
				rt.unwind = append(rt.unwind, vmUnwindFrame{kind: vmUnwindLoop})
			}
		case vm.OpLoopStep:
			loop := rt.loops[len(rt.loops)-1]
			var child *evaluation
			var reader *planObjectReader
			child, reader, err = loop.step()
			if err != nil {
				break
			}
			if child == nil {
				regs[ins.A] = loop.finish()
				rt.leave(nil)
				pc = ins.K
			} else {
				rt.unwind = append(rt.unwind, vmUnwindFrame{kind: vmUnwindIteration, state: state, reader: reader})
				rt.state = child
				direct := false
				if loop.direct != nil && (loop.kind == documentMapLoop || loop.kind == documentWalkLoop) &&
					loop.direct.markDepth < vmDirectMaxMarks-1 && loop.direct.schemaDepth < vmDirectMaxDepth-1 {
					loop.direct.saveMark(nil)
					if loop.measure.count != 0 {
						loop.direct.writeByte(',')
					}
					loop.direct.pushSchema(loop.directSchema)
					loop.directMarkPending = true
					direct = true
				}
				pc = rt.call(loop.body, pc, ins.B, direct)
			}
		case vm.OpLoopAccept:
			rt.leave(nil)
			err = rt.loops[len(rt.loops)-1].accept(rt.state, regs[ins.B])
		case vm.OpUnary:
			plan := rt.program.unpack(node)
			sourceOperands := rt.program.operandsAt(ins.K)
			var source *expressionOperands
			if ins.K != 0 {
				source = &sourceOperands
			}
			value, unaryErr := runDocumentUnary(&plan, source, state, rt.planned(regs[ins.B]))
			regs[ins.A], err = vmRegister(value), unaryErr
			if err == nil && plan.op == "associate" {
			}
		case vm.OpOperandsBegin:
			rt.assemblers = append(rt.assemblers, vmOperandFrame{start: len(rt.operands)})
		case vm.OpOperandsAdd:
			err = rt.addOperand(node.Path, regs[ins.B])
		case vm.OpOperandsEnd, vm.OpEqual:
			regs[ins.A], err = rt.finishOperands(node, ins.K, ins.Op == vm.OpEqual)
		case vm.OpJoinArray:
			if rt.tape != nil && regs[ins.B].tag() == vmArray {
				regs[ins.A], err = rt.joinTapeArray(regs[ins.B], state.budget.limits.BufferBytes)
				break
			}
			value, joinErr := joinDocumentArray(rt.output(regs[ins.B]), state.budget.limits.BufferBytes)
			regs[ins.A], err = vmRegister(value), joinErr
		case vm.OpProjection:
			plan := rt.program.unpack(node)
			if plan.op == "check_fields" {
				regs[ins.A] = regs[ins.B]
				err = plan.validateObjectFields(state, rt.output(regs[ins.B]))
			} else {
				value, projectionErr := plan.projectObject(rt.output(regs[ins.B]))
				regs[ins.A], err = vmRegister(value), projectionErr
				if err == nil {
				}
			}
		case vm.OpRemember:
			plan := rt.program.unpack(node)
			value, rememberErr := plan.rememberWithOperands(*state, rt.output(regs[ins.B]), rt.planned(regs[2]))
			regs[ins.A], err = vmRegister(value), rememberErr
		case vm.OpPointerBegin:
			pointer, pointerErr := beginDocumentPointer(rt.output(regs[ins.B]))
			err = pointerErr
			if err == nil {
				rt.pointers = append(rt.pointers, pointer)
			}
		case vm.OpPointerAppend:
			err = appendDocumentPointer(rt.pointers[len(rt.pointers)-1], rt.output(regs[ins.B]), state.budget.limits.BufferBytes)
		case vm.OpPointerEnd:
			regs[ins.A] = vmString(popVMStack(&rt.pointers).String())
		case vm.OpFromEntries:
			plan := rt.program.unpack(node)
			var fields map[string]JSONOutput
			fields, err = plan.entryOperandsToFields(*state, rt.output(regs[ins.B]))
			if err == nil {
				output := JSONObject(fields)
				regs[ins.A] = vmRegister(plannedOutput{output: output, bytes: normalizedOutputBytes(output)})
			}
		case vm.OpStreamEffect:
			value, effectErr := rt.streamEffect(addr, rt.planned(regs[ins.B]))
			regs[ins.A], err = vmRegister(value), effectErr
		case vm.OpStreamEffectOpen:
			value, next, effectErr := rt.streamEffectOpen(addr, rt.planned(regs[ins.B]))
			regs[ins.A], err = vmRegister(value), effectErr
			if !next {
				pc = ins.K
			}
		case vm.OpStreamEffectClose:
			value, effectErr := rt.streamEffectClose(addr, rt.planned(regs[ins.B]))
			regs[ins.A], err = vmRegister(value), effectErr
		case vm.OpIndexValues:
			plan := rt.program.unpack(node)
			value, indexErr := plan.readStreamIndexValues(*state)
			regs[ins.A], err = vmRegister(value), indexErr
		case vm.OpIndexSize:
			var size int
			if node.Flags()&documentStreamIndex != 0 {
				size = state.streamTransaction.indexSize(int(ins.K))
			} else {
				size = len(state.indexes.frames[ins.K].values)
			}
			regs[ins.A] = vmInt(int64(size))
		case vm.OpItemIndex:
			regs[ins.A] = vmInt(int64(state.itemIndex))
		case vm.OpIsCarrier:
			source := rt.program.operandsAt(ins.K)
			value, carrierErr := isCarrierAt(&source, *state)
			regs[ins.A], err = vmRegister(value), carrierErr
		}
		if err != nil {
			return vmVal{}, locateMappingError(rt.program.pathText(node.Path), err)
		}
		continue
	returned:
		completed := popVMStack(&rt.calls)
		result := completed.regs[0]
		if completed.nativeSlot != 0 {
			if completed.nativeDirect && rt.direct != nil {
				nd := popVMStack(&rt.nativeDirects)
				d := rt.direct
				var nodesDelta, relMaxDepth int
				if d.meter != nil {
					nodesDelta = d.meter.nodes - nd.directMeterNodes
					relMaxDepth = d.meter.maxDepth - nd.directMeterDepth
					if nd.directMeterMaxDepth > d.meter.maxDepth {
						d.meter.maxDepth = nd.directMeterMaxDepth
					}
				}
				if result.tag() == vmDirect {
					var forwardValid bool
					var forwardSteps uint
					if d.forward != nil {
						forwardValid = nd.directForwardValid && d.forward.valid
						forwardSteps = d.forward.traversal.steps - nd.directForwardSteps
					}
					ok := d.meterErr == nil && !d.overflowed && d.frameStable
					state.nativeRegions.leaveDirect(completed.nativeSlot, nd.directStart, len(d.buf), nodesDelta, relMaxDepth, forwardValid, forwardSteps, nd.directSchema, ok, state.budget)
				} else {
					state.nativeRegions.leave(completed.nativeSlot, rt.planned(result), state.budget)
				}
			} else {
				state.nativeRegions.leave(completed.nativeSlot, rt.planned(result), state.budget)
			}
		}
		if len(rt.calls) == 0 {
			return result, nil
		}
		rt.calls[len(rt.calls)-1].regs[completed.returnReg] = result
		pc = completed.returnPC
	}
}

// --- vm_expression.go ---

type documentOpcode uint8

const (
	documentKernel documentOpcode = iota
	documentRead
	documentLiteral
	documentOmit
	documentBranch
	documentChoose
	documentEnum
	documentBind
	documentArray
	documentObject
	documentExists
	documentPresent
	documentNot
	documentEqual
	documentLength
	documentInputScope
	documentIndexScope
	documentVisit
	documentLoop
	documentUnary
	documentOperands
	documentProjection
	documentRemember
	documentPointerJoin
	documentFromEntries
	documentStreamEffect
)

type documentInstruction struct {
	op                       documentOpcode
	source, selected, other  uint32
	predicate                uint32
	firstOperand, operandLen uint32
}

type documentFieldOperands struct {
	key            string
	keyBytes       int
	quotedKeyColon string
	core           coreFieldID
}

func makeDocumentFieldOperand(key string, keyBytes int) documentFieldOperands {
	var quoted string
	if keyBytes == len(key)+2 {
		quoted = `"` + key + `":`
	} else {
		quoted = StringValue(key).raw + ":"
	}
	return documentFieldOperands{key: key, keyBytes: keyBytes, quotedKeyColon: quoted, core: coreFieldIDForKey(key)}
}

type documentExpressionProgram struct {
	*documentExecutable
	entries map[*compiledOutputPlan]uint32
}

type documentExecutable struct {
	bytecode     vm.Program
	roots        []uint32
	rootBindings []documentRootBinding
	operations   []string
	readSources  []string
	coreSegments []uint32
	fieldKeys    []documentFieldOperands
	details      []expressionDetails
	auxiliary    []documentEntryAuxiliary
	scopes       []documentScopeOperands
	integerPaths []uint32
}

func (options EvaluationContext) WithDocumentInstructions() EvaluationContext {
	options.useDocumentInstructions = true
	return options
}

func lowerAdmittedDocument(root *compiledOutputPlan, limits Limits) (*documentExpressionProgram, error) {
	return lowerAdmittedExpressionRoots([]*compiledOutputPlan{root}, limits)
}

func lowerAdmittedExpressionRoots(roots []*compiledOutputPlan, limits Limits) (*documentExpressionProgram, error) {
	return lowerAdmittedExpressionRootsInto(roots, limits, nil)
}

func lowerAdmittedExpressionRootsInto(roots []*compiledOutputPlan, limits Limits, builder *documentProgramBuilder) (*documentExpressionProgram, error) {
	maxAddress := int(min(uint64(math.MaxUint32), uint64(math.MaxInt)))
	instructions := min(limits.Nodes, maxAddress-1) + 1
	return lowerExpressionProgramCheckedInto(roots, limits.Depth+1, instructions, limits.Nodes, 4*min(instructions, maxAddress/4), builder)
}

func lowerExpressionProgramCheckedInto(roots []*compiledOutputPlan, depthLimit, instructions, slots, operands int, builder *documentProgramBuilder) (*documentExpressionProgram, error) {
	standalone := builder == nil
	if standalone {
		builder = newDocumentProgramBuilder()
	}
	base := uint32(len(builder.bytecode.Entries) - 1)
	workspace := builder.scratch
	if workspace.entries == nil {
		workspace.entries = make(map[*compiledOutputPlan]uint32)
	}
	program := &documentExpressionProgram{entries: workspace.entries, documentExecutable: builder.documentExecutable}
	code := append(workspace.code[:0], documentInstruction{})
	children := workspace.children[:0]
	plans := append(workspace.plans[:0], nil)
	cases := workspace.cases
	if !standalone {
		defer func() {
			clear(plans)
			clear(workspace.entries)
			clear(cases)
			builder.scratch = documentLoweringScratch{code[:0], children[:0], plans[:0], workspace.entries, cases}
			program.entries = nil
		}()
	}
	var lower func(*compiledOutputPlan, int) (uint32, error)
	lower = func(plan *compiledOutputPlan, depth int) (uint32, error) {
		if plan == nil {
			return 0, nil
		}
		if !plan.isExecutable() {
			return 0, fmt.Errorf("%s: document instruction has no executable lowering", plan.expression.path)
		}
		if depth >= depthLimit {
			return 0, fmt.Errorf("%s: document instruction depth budget exceeded", plan.expression.path)
		}
		if id := program.entries[plan]; id != 0 {
			return id, nil
		}
		if len(code) >= instructions || uint64(base)+uint64(len(code)) >= math.MaxUint32 {
			return 0, fmt.Errorf("%s: document instruction budget exceeded", plan.expression.path)
		}
		if max(plan.bindingSlots, plan.indexSlots) > slots {
			return 0, fmt.Errorf("%s: document slot budget exceeded", plan.expression.path)
		}
		local := len(code)
		id := base + uint32(local)
		program.entries[plan] = id
		code = append(code, documentInstruction{})
		plans = append(plans, plan)
		entry := documentInstruction{op: plan.opcode}
		for _, child := range [...]struct {
			plan *compiledOutputPlan
			addr *uint32
		}{{plan.source, &entry.source}, {plan.when, &entry.predicate}, {plan.body, &entry.selected}, {plan.then, &entry.selected}, {plan.otherwise, &entry.other}} {
			if child.plan != nil {
				address, err := lower(child.plan, depth+1)
				if err != nil {
					return 0, err
				}
				*child.addr = address
			}
		}
		if entry.op == documentBranch {
			entry.source = entry.predicate
		}
		fields, branches := plan.readCollections()
		keys := sortedKeys(branches)
		if len(keys) != 0 {
			if cases == nil {
				cases = make(map[uint32][]string)
			}
			cases[id] = keys
		}
		count := len(plan.items) + len(fields) + len(keys)
		if count > slots || count > operands-len(children) {
			return 0, fmt.Errorf("%s: document operand budget exceeded", plan.expression.path)
		}
		start := len(children)
		entry.firstOperand, entry.operandLen = uint32(start), uint32(count)
		children = append(children, make([]uint32, count)...)
		add := func(child *compiledOutputPlan) error {
			address, err := lower(child, depth+1)
			children[start] = address
			start++
			return err
		}
		for _, item := range plan.items {
			if err := add(item); err != nil {
				return 0, err
			}
		}
		for _, field := range fields {
			if err := add(field.expression); err != nil {
				return 0, err
			}
		}
		for _, key := range keys {
			if err := add(branches[key]); err != nil {
				return 0, err
			}
		}
		code[local] = entry
		return id, nil
	}
	for _, root := range roots {
		address, err := lower(root, 0)
		if err != nil {
			return nil, err
		}
		if standalone {
			program.roots = append(program.roots, address)
		}
		if root != nil && root.bindingSlots != 0 {
			program.rootBindings = append(program.rootBindings, documentRootBinding{address, uint32(root.bindingSlots)})
		}
	}
	if standalone {
		builder.reserve(len(code)-1, len(code)*3)
	}
	builder.appendProgram(base, code, children, plans, cases)
	if standalone {
		builder.finish()
	}
	return program, nil
}

func documentOpcodeFor(operation string) documentOpcode {
	switch operation {
	case "read":
		return documentRead
	case "literal":
		return documentLiteral
	case "omit":
		return documentOmit
	case "if":
		return documentBranch
	case "choose":
		return documentChoose
	case "enum":
		return documentEnum
	case "let":
		return documentBind
	case "array":
		return documentArray
	case "object":
		return documentObject
	case "exists":
		return documentExists
	case "present":
		return documentPresent
	case "not":
		return documentNot
	case "equal":
		return documentEqual
	case "length":
		return documentLength
	case "with_input":
		return documentInputScope
	case "with_index":
		return documentIndexScope
	case "visit":
		return documentVisit
	case "map", "flatmap", "filter", "walk", "recur", "group_runs":
		return documentLoop
	case "cast", "strip_prefix", "trim_prefix", "split_data_uri", "lower", "quote_string", "has_prefix", "contains", "has_control", "matches_charset", "utf16_length",
		"parse_json", "stringify_json", "type", "is_integer", "is_integral", "reject", "sort", "check_usage", "check_links", "recall", "forget",
		"capture_native", "capture_source", "native_matches", "replay_native", "keys", "entries", "associate", "json_digest":
		return documentUnary
	case "all", "any", "equal_text", "integer", "merge", "merge_deep", "concat", "join", "merge_usage":
		return documentOperands
	case "project", "check_fields":
		return documentProjection
	case "remember":
		return documentRemember
	case "pointer_join":
		return documentPointerJoin
	case "from_entries":
		return documentFromEntries
	case "resolve_item", "track_text", "track_array", "track_position", "project_range", "require_disposition", "track_tool", "buffer_text", "buffer_array", "read_delivered_item", "resume_text", "resume_tool":
		return documentStreamEffect
	default:
		return documentKernel
	}
}

func (program *documentExecutable) execute(root uint32, state *evaluation) (plannedOutput, error) {
	return program.executeBytecode(root, state, false, nil)
}

func (program *documentExecutable) executeRoot(index int, state evaluation) (plannedOutput, error) {
	return bindRuntimeExpression(program, index).build(state)
}

type evalPoolEntry struct {
	eval     evaluation
	bindings []JSONOutput
}

var evalPool = sync.Pool{New: func() any { return new(evalPoolEntry) }}

func (program *documentExecutable) executeAddress(root uint32, state evaluation) (plannedOutput, error) {
	if !program.hasRootAddress(root) {
		return plannedOutput{}, fmt.Errorf("mapping has no admitted instruction root")
	}
	entry := evalPool.Get().(*evalPoolEntry)
	active := &entry.eval
	*active = state
	if active.capture != nil {
		capture := *active.capture
		capture.bindings = nil
		active.capture = &capture
	}
	pooledBindings := false
	if count := int(program.bindingCount(root)); count != 0 && active.bindings == nil && active.control == nil && active.capture == nil {
		if cap(entry.bindings) < count {
			entry.bindings = make([]JSONOutput, count)
		} else {
			entry.bindings = entry.bindings[:count]
		}
		active.bindings = entry.bindings
		pooledBindings = true
	}
	program.initializeRoot(root, active)
	out, err := program.execute(root, active)
	if pooledBindings {
		clear(entry.bindings)
	}
	*active = evaluation{}
	evalPool.Put(entry)
	return out, err
}

func (program *documentExecutable) hasRootAddress(root uint32) bool {
	return program != nil && root != 0 && uint64(root) < uint64(len(program.bytecode.Entries))
}

func (program *documentExecutable) initializeRoot(root uint32, state *evaluation) {
	state.checkCancellationOnNextStep()
	if count := program.bindingCount(root); count != 0 {
		if uint32(len(state.bindings)) < count {
			state.ensureControlBindings()
			if uint32(len(state.bindings)) < count {
				state.bindings = make([]JSONOutput, count)
			}
		}
		if state.capture != nil && uint32(len(state.capture.bindings)) < count {
			state.capture.bindings = make([]nativeLocation, count)
		}
	}
}

func enterDocumentInputScope(source *expressionOperands, bodyReads uint8, state evaluation, output JSONOutput) (evaluation, *planObjectReader, error) {
	if output.IsZero() {
		return evaluation{}, nil, fmt.Errorf("with_input requires a present value")
	}
	state = scopeDocumentInput(source, state, output)
	var reader *planObjectReader
	if output.node == nil && bodyReads >= objectReuseReads && output.value.IsObject() && state.objectReader.ownerFor(output.value) == nil {
		reader = &planObjectReader{root: spanIdentity(output.value.raw), fields: state.objectReader.fieldsFor(output.value), parent: state.objectReader}
		state.objectReader = reader
	}
	return state, reader, nil
}

func scopeDocumentInput(source *expressionOperands, state evaluation, output JSONOutput) evaluation {
	state.input = output.value
	state.coreRequest = nil
	state.hasScopedInput = true
	if state.capture != nil {
		capture := *state.capture
		capture.input, capture.hasInputScope = source.nativeReadLocation(state.capture), true
		state.capture = &capture
	}
	state.scopedInput = output
	state.scopedRegister = vmVal{}
	state.inputReader = nil
	return state
}

func openDocumentIndexScope(slot, indexSlots uint32, policy string, state evaluation) (evaluation, *outputIndex) {
	if state.indexes == nil {
		state.indexes = &indexEvaluationState{frames: make([]*outputIndex, indexSlots)}
	}
	previous := state.indexes.frames[slot]
	state.indexes.frames[slot] = &outputIndex{values: make(map[string]plannedOutput), policy: policy}
	return state, previous
}

func closeDocumentIndexScope(slot uint32, state *evaluation, previous *outputIndex) {
	index := state.indexes.frames[slot]
	state.indexes.frames[slot] = previous
	state.indexes.entries -= len(index.values)
	state.indexes.bytes -= index.bytes
}

func openDocumentVisit(source *expressionOperands, body uint32, itemReads uint8, state evaluation, output JSONOutput) (evaluation, *planObjectReader, error) {
	if output.IsZero() {
		return evaluation{}, nil, fmt.Errorf("visit requires a present value")
	}
	state.walkDepth++
	state.budget.walkNodes++
	if state.walkDepth > state.budget.limits.Depth {
		return evaluation{}, nil, resourceFailure("evaluation", "depth", state.budget.limits.Depth, state.walkDepth)
	}
	if state.budget.walkNodes > state.budget.limits.Nodes {
		return evaluation{}, nil, resourceFailure("evaluation", "nodes", state.budget.limits.Nodes, state.budget.walkNodes)
	}
	state.documentWalk = body
	state.bindIterationItem(0, &output, nil)
	if state.capture != nil {
		capture := *state.capture
		capture.item = source.nativeReadLocation(state.capture)
		state.capture = &capture
	}
	var reader *planObjectReader
	if output.node == nil && itemReads >= objectReuseReads && output.value.IsObject() {
		reader = &planObjectReader{root: spanIdentity(output.value.raw), parent: state.objectReader}
		state.objectReader = reader
	}
	return state, reader, nil
}

// --- vm_kernel.go ---

func queryDocumentRequestObject(op string, source *expressionOperands, state evaluation) (plannedOutput, error) {
	object, present, err := source.readRequestObject(state)
	if err != nil {
		return plannedOutput{}, err
	}
	if op == "keys" {
		if !present || object == nil {
			return plannedOutput{}, fmt.Errorf("expected JSON object")
		}
		keys := make([]string, 0, len(object))
		for key := range object {
			keys = append(keys, coreJSONKey(key))
		}
		slices.Sort(keys)
		return buildDocumentKeyArray(state, slices.Compact(keys))
	}
	kind := "object"
	if !present {
		kind = "missing"
	} else if object == nil {
		kind = "null"
	}
	return plannedLeaf(StringValue(kind)), nil
}

func finishDocumentOperands(plan *expressionOperands, state *evaluation, operands []plannedOutput, operandPath func(int) string) (plannedOutput, error) {
	switch plan.op {
	case "merge":
		return plan.mergeObjects(operands)
	case "merge_deep":
		fields, err := plan.mergeDeepOperands(*state, operands)
		if err != nil {
			return plannedOutput{}, err
		}
		output := JSONObject(fields)
		return plannedOutput{output, normalizedOutputBytes(output)}, nil
	case "concat":
		return concatPlannedArrays(operands, state.budget.limits.Nodes, state.cache)
	case "merge_usage":
		return mergePlannedUsage(*state, operands)
	case "join":
		var joined strings.Builder
		for _, operand := range operands {
			if err := appendJoinedText(&joined, operand.output, state.budget.limits.BufferBytes); err != nil {
				return plannedOutput{}, err
			}
		}
		return plannedLeaf(StringValue(joined.String())), nil
	case "integer":
		return plan.integerFromOperands(operands, operandPath)
	case "equal_text":
		left, err := readTextParts(*state, operands[0].output)
		if err != nil {
			return plannedOutput{}, err
		}
		right, err := readTextParts(*state, operands[1].output)
		if err != nil {
			return plannedOutput{}, err
		}
		return plannedLeaf(coreBoolean(equalTextParts(left, right))), nil
	default:
		isAll := plan.op == "all"
		result := isAll
		for _, operand := range operands {
			isTrue, err := readPlannedBoolean(operand.output)
			if err != nil {
				return plannedOutput{}, err
			}
			if isAll {
				result = result && isTrue
			} else {
				result = result || isTrue
			}
		}
		return plannedLeaf(coreBoolean(result)), nil
	}
}

func joinDocumentArray(output JSONOutput, byteLimit int) (plannedOutput, error) {
	items, err := newScalarArrayReader(output)
	if err != nil {
		return plannedOutput{}, err
	}
	var joined strings.Builder
	for item, ok := items.next(); ok; item, ok = items.next() {
		if err := appendJoinedText(&joined, item, byteLimit); err != nil {
			return plannedOutput{}, err
		}
	}
	return plannedLeaf(StringValue(joined.String())), nil
}

func beginDocumentPointer(output JSONOutput) (*strings.Builder, error) {
	prefix, err := readPlannedString(output)
	if err != nil {
		return nil, fmt.Errorf("pointer prefix must be a string: %w", err)
	}
	if _, err := parsePointer(prefix); err != nil {
		return nil, err
	}
	pointer := new(strings.Builder)
	pointer.WriteString(prefix)
	return pointer, nil
}

func appendDocumentPointer(pointer *strings.Builder, output JSONOutput, limit int) error {
	segment, err := readPlannedString(output)
	if err != nil {
		return fmt.Errorf("pointer segment must be a string: %w", err)
	}
	bytes := 1 + len(segment) + strings.Count(segment, "~") + strings.Count(segment, "/")
	if bytes > limit-pointer.Len() {
		return resourceFailure("evaluation", "bytes", limit, pointer.Len()+bytes)
	}
	pointer.WriteByte('/')
	pointer.WriteString(escapePointer(segment))
	return nil
}

func runDocumentUnary(expression, sourceData *expressionOperands, state *evaluation, source plannedOutput) (plannedOutput, error) {
	switch expression.op {
	case "type":
		return plannedLeaf(StringValue(plannedJSONType(source.output))), nil
	case "is_integer", "is_integral":
		if source.output.node != nil {
			return plannedLeaf(coreBoolean(false)), nil
		}
	case "cast":
		if source.output.node != nil {
			return plannedOutput{}, fmt.Errorf("unsupported or lossy scalar conversion to %s", expression.to)
		}
	case "split_data_uri":
		output, err := splitDataURI(source.output)
		return plannedOutput{output, normalizedOutputBytes(output)}, err
	case "parse_json":
		if source.output.node != nil {
			return plannedOutput{}, fmt.Errorf("expected a string")
		}
	case "stringify_json":
		if source.output.node != nil {
			value, err := source.output.Encode(context.WithoutCancel(state.ctx))
			if err != nil {
				return plannedOutput{}, err
			}
			return plannedLeaf(StringValue(value.raw)), nil
		}
	case "sort", "associate":
		return expression.keyedArrayOutput(*state, source)
	case "keys":
		keys, err := outputObjectKeys(source.output)
		if err != nil {
			return plannedOutput{}, err
		}
		return buildDocumentKeyArray(*state, keys)
	case "entries":
		fields, err := expression.entryFieldsFromOutput(source.output)
		if err != nil {
			return plannedOutput{}, err
		}
		return buildEntriesFromFields(*state, expression.diagnosticPath(), fields)
	case "json_digest":
		return digestPlannedDocumentValue(*state, source)
	case "check_usage":
		return checkPlannedUsage(*state, source)
	case "check_links":
		return expression.checkPlannedLinks(*state, source)
	case "recall":
		return expression.recallWithKey(*state, source.output)
	case "forget":
		return expression.forgetWithKey(*state, source.output)
	case "capture_native", "capture_source":
		return captureExpressionWire(expression.op, sourceData, *state, source)
	case "native_matches", "replay_native":
		return expression.selectNativeTarget(*state, source)
	case "reject":
		if sourceData == nil {
			return plannedOutput{}, expression.rejection
		}
		path, err := readPlannedString(source.output)
		if err != nil {
			return plannedOutput{}, fmt.Errorf("rejection location requires a pointer string: %w", err)
		}
		if _, err := parsePointer(path); err != nil {
			return plannedOutput{}, fmt.Errorf("invalid rejection location: %w", err)
		}
		failure := *expression.rejection
		failure.diagnostic.Path = path
		return plannedOutput{}, &failure
	}
	value, err := expression.applyScalar(source.output.value, state.budget.limits)
	return plannedLeaf(value), err
}

type documentLoopKind uint8

const (
	documentMapLoop documentLoopKind = iota
	documentFlatMapLoop
	documentFilterLoop
	documentRunsLoop
	documentWalkLoop
)

var documentLoopPool = sync.Pool{New: func() any { return new(documentLoopState) }}

type documentLoopState struct {
	program           *documentExecutable
	path              uint32
	source            expressionOperands
	itemReads         uint8
	body              uint32
	state, child      evaluation
	items             scalarArrayReader
	output, run       *jsonOutputNode
	tape              *vmTape
	direct            *vmDirectWriter
	directSchema      *wireSchemaPlan
	directStart       int
	directMarkPending bool
	group, cursor     uint32
	coreArray         vmVal
	itemRegister      vmVal
	reader            planObjectReader
	item              JSONOutput
	measure           documentArrayMeasure
	logical, index    int
	capacity          int
	kind              documentLoopKind
	capture           bool
	lastMatch         bool
}

func (program *documentExecutable) openLoop(node vm.Entry, scope documentScopeOperands, state evaluation, register vmVal, tape *vmTape, direct *vmDirectWriter) (*documentLoopState, error) {
	body := scope.body
	operation := program.operation(node)
	kind := documentMapLoop
	switch operation {
	case "flatmap":
		kind = documentFlatMapLoop
	case "filter":
		kind = documentFilterLoop
	case "group_runs":
		kind = documentRunsLoop
	case "walk", "recur":
		state.walkDepth++
		if state.walkDepth > state.budget.limits.Depth {
			return nil, resourceFailure("evaluation", "depth", state.budget.limits.Depth, state.walkDepth)
		}
		if operation == "walk" {
			state.documentWalk = body
		}
		kind, body = documentWalkLoop, state.documentWalk
	}
	var items scalarArrayReader
	var cursor uint32
	capacity := 0
	if register.tag() == vmArray {
		group := tape.container(register)
		capacity, cursor = group.count, group.first
	} else if register.tag() != vmCore || kind == documentRunsLoop || register.coreKind() != vmCoreNodes && register.coreKind() != vmCoreTools {
		output := tape.output(register)
		var err error
		items, err = newScalarArrayReader(output)
		if err != nil {
			return nil, fmt.Errorf("%s/source: %w", program.pathText(node.Path), err)
		}
		if output.node != nil {
			capacity = output.node.itemCount()
		} else if kind != documentFilterLoop && kind != documentRunsLoop {
			items.embedded = false
		}
	}
	loop := documentLoopPool.Get().(*documentLoopState)
	child := program.bytecode.Entries[body]
	*loop = documentLoopState{program: program, path: node.Path, itemReads: child.ItemReads(),
		body: body, state: state, items: items, kind: kind, capacity: capacity, tape: tape, cursor: cursor, measure: documentArrayMeasure{bytes: 2}}
	if register.tag() == vmCore && items.node == nil && items.raw == "" {
		loop.coreArray = register
	}
	if direct != nil && (kind == documentMapLoop || kind == documentFilterLoop || kind == documentWalkLoop) {
		schema := direct.currentSchema()
		direct.forward.container(schema, ArrayType)
		var itemSchema *wireSchemaPlan
		if schema != nil {
			itemSchema = schema.items
		}
		loop.direct = direct
		loop.directSchema = itemSchema
		loop.directStart = direct.bytes
		direct.writeByte('[')
		direct.meterToken(1)
	} else if tape != nil && kind != documentRunsLoop {
		loop.group = tape.group()
	} else {
		loop.output = &jsonOutputNode{}
	}
	if kind != documentRunsLoop && state.capture != nil {
		walk := program.bytecode.Entries[state.documentWalk].Flags()
		visible := documentSourceCapture
		if !state.capture.isNativeDisabled {
			visible |= documentCapture
		}
		loop.capture = child.Flags()&visible != 0 || child.Flags()&documentRecursion != 0 && (state.documentWalk == 0 || walk&visible != 0)
		if loop.capture {
			loop.source = program.operandsAt(scope.source)
		}
	}
	if loop.output != nil && kind != documentFlatMapLoop && kind != documentRunsLoop {
		reservePlannedItems(loop.output, capacity)
	}
	return loop, nil
}

func releaseDocumentLoop(loop *documentLoopState) {
	*loop = documentLoopState{}
	documentLoopPool.Put(loop)
}

func (loop *documentLoopState) step() (*evaluation, *planObjectReader, error) {
	var item JSONOutput
	loop.itemRegister = vmVal{}
	if !loop.coreArray.absent() {
		var exists bool
		loop.itemRegister, exists = loop.tape.coreArrayItem(loop.coreArray, loop.index)
		if !exists {
			return nil, nil, nil
		}
	} else if loop.cursor != 0 {
		entry := loop.tape.item(loop.cursor)
		loop.cursor = entry.next
		if entry.value.isContainer() || entry.value.tag() == vmCore {
			loop.itemRegister = entry.value
		} else {
			item = loop.tape.output(entry.value)
		}
	} else {
		if loop.items.raw == "" && loop.items.node == nil {
			return nil, nil, nil
		}
		var exists bool
		item, exists = loop.items.next()
		if !exists {
			return nil, nil, nil
		}
	}
	loop.item = item
	if loop.index == 0 && loop.kind != documentRunsLoop {
		loop.state.checkCancellationOnNextStep()
	}
	if loop.kind == documentWalkLoop {
		loop.state.budget.walkNodes++
		if loop.state.budget.walkNodes > loop.state.budget.limits.Nodes {
			return nil, nil, resourceFailure("evaluation", "nodes", loop.state.budget.limits.Nodes, loop.state.budget.walkNodes)
		}
	}
	loop.child = loop.state
	child := &loop.child
	if loop.kind != documentRunsLoop {
		child.capture = nil
		if loop.capture {
			child.capture = loop.state.capture.forOperandItem(&loop.source, loop.index)
		}
	}
	child.bindIterationItem(loop.index, &loop.item, nil)
	child.itemRegister = loop.itemRegister
	loop.index++
	var reader *planObjectReader
	if item.node == nil && loop.kind != documentFilterLoop && loop.kind != documentRunsLoop && loop.itemReads >= objectReuseReads && item.value.IsObject() {
		loop.reader = planObjectReader{root: spanIdentity(item.value.raw), parent: child.objectReader}
		reader, child.objectReader = &loop.reader, &loop.reader
	}
	return child, reader, nil
}

func (loop *documentLoopState) accept(state *evaluation, register vmVal) error {
	if loop.direct != nil {
		if loop.kind == documentFilterLoop {
			match, err := register.boolValue()
			if err != nil {
				return err
			}
			if !match {
				return nil
			}
			if !loop.itemRegister.absent() {
				register = loop.itemRegister
			} else {
				register = vmRegister(plannedOutput{loop.item, normalizedOutputBytes(loop.item)})
			}
			if loop.measure.count != 0 {
				loop.direct.writeByte(',')
			}
			if err := loop.direct.writeValue(register, loop.directSchema, loop.tape, state.cache); err != nil {
				return err
			}
			loop.measure.count++
			return nil
		}
		if loop.directMarkPending {
			loop.directMarkPending = false
			if register.absent() {
				loop.direct.restoreMark(nil)
				return nil
			}
			itemSchema := loop.direct.popSchema()
			loop.direct.discardMark()
			loop.logical += register.bytes() + 1
			if loop.logical > state.budget.limits.BufferBytes {
				return resourceFailure("evaluation", "bytes", state.budget.limits.BufferBytes, loop.logical)
			}
			if loop.measure.count+1 > state.budget.limits.Nodes {
				return resourceFailure("evaluation", "nodes", state.budget.limits.Nodes, loop.measure.count+1)
			}
			if register.tag() != vmDirect {
				if err := loop.direct.writeValue(register, itemSchema, loop.tape, state.cache); err != nil {
					return err
				}
			}
			loop.measure.count++
			return nil
		}
		if register.absent() {
			return nil
		}
		loop.logical += register.bytes() + 1
		if loop.logical > state.budget.limits.BufferBytes {
			return resourceFailure("evaluation", "bytes", state.budget.limits.BufferBytes, loop.logical)
		}
		if loop.measure.count+1 > state.budget.limits.Nodes {
			return resourceFailure("evaluation", "nodes", state.budget.limits.Nodes, loop.measure.count+1)
		}
		if loop.measure.count != 0 {
			loop.direct.writeByte(',')
		}
		if err := loop.direct.writeValue(register, loop.directSchema, loop.tape, state.cache); err != nil {
			return err
		}
		loop.measure.count++
		return nil
	}
	if loop.kind == documentFilterLoop || loop.kind == documentRunsLoop {
		match, err := register.boolValue()
		if err != nil {
			if loop.kind == documentRunsLoop {
				return fmt.Errorf("%s/when: %w", loop.program.pathText(loop.path), err)
			}
			return err
		}
		if loop.kind == documentFilterLoop && !match {
			return nil
		}
		if !loop.itemRegister.absent() {
			register = loop.itemRegister
		} else {
			register = vmRegister(plannedOutput{loop.item, normalizedOutputBytes(loop.item)})
		}
		if loop.kind == documentRunsLoop {
			return loop.appendRun(state, plannedOutput{loop.tape.output(register), register.bytes()}, match)
		}
	} else if register.absent() {
		return nil
	}
	loop.logical += register.bytes() + 1
	if loop.group != 0 {
		if loop.kind == documentFlatMapLoop {
			var err error
			loop.measure.bytes, err = loop.tape.appendArray(loop.group, loop.measure.bytes, register, state.cache)
			if err != nil {
				return err
			}
		} else {
			register = register.normalized(state.cache)
			loop.measure.bytes += loop.tape.add(loop.group, 0, register) + register.bytes()
		}
		loop.measure.count = loop.tape.groups[loop.group-1].count
	} else {
		value := plannedOutput{loop.tape.output(register), register.bytes()}
		if loop.kind == documentFlatMapLoop {
			if err := loop.appendArray(value, state); err != nil {
				return err
			}
		} else {
			loop.appendItem(value.normalizeForContainer(state.cache))
		}
	}
	if loop.kind != documentFilterLoop {
		if loop.logical > state.budget.limits.BufferBytes {
			return resourceFailure("evaluation", "bytes", state.budget.limits.BufferBytes, loop.logical)
		}
		if loop.measure.count > state.budget.limits.Nodes {
			return resourceFailure("evaluation", "nodes", state.budget.limits.Nodes, loop.measure.count)
		}
	}
	return nil
}

func (loop *documentLoopState) appendRun(state *evaluation, value plannedOutput, match bool) error {
	value = value.normalizeForContainer(state.cache)
	if loop.index == 1 || match != loop.lastMatch {
		loop.measure.add(2, 1)
		loop.lastMatch = match
		loop.run = &jsonOutputNode{}
		loop.output.appendDirectItem(JSONOutput{node: loop.run})
	} else {
		loop.measure.bytes++
	}
	loop.measure.bytes += value.bytes
	if loop.measure.bytes > state.budget.limits.BufferBytes {
		return resourceFailure("evaluation", "bytes", state.budget.limits.BufferBytes, loop.measure.bytes)
	}
	loop.run.appendDirectItem(value.output)
	return nil
}

func (loop *documentLoopState) appendArray(value plannedOutput, state *evaluation) error {
	items, err := newScalarArrayReader(value.output)
	if err != nil {
		return err
	}
	if value.output.node != nil {
		count := value.output.node.itemCount()
		if count != 0 {
			reservePlannedItems(loop.output, loop.capacity)
			loop.measure.add(value.bytes-2, count)
			for index := range count {
				loop.output.appendDirectItem(value.output.node.itemAt(index))
			}
		}
		return nil
	}
	for item, exists := items.next(); exists; item, exists = items.next() {
		reservePlannedItems(loop.output, loop.capacity)
		loop.appendItem((plannedOutput{item, normalizedOutputBytes(item)}).normalizeForContainer(state.cache))
	}
	return nil
}

func (loop *documentLoopState) appendItem(value plannedOutput) {
	loop.measure.add(value.bytes, 1)
	loop.output.appendDirectItem(value.output)
}

func (loop *documentLoopState) finish() vmVal {
	if loop.direct != nil {
		loop.direct.meterToken(-1)
		loop.direct.writeByte(']')
		return vmDirectValue(loop.direct.bytes - loop.directStart)
	}
	if loop.group != 0 {
		return vmContainer(vmArray, loop.group, loop.measure.bytes)
	}
	if loop.kind != documentFilterLoop && loop.kind != documentRunsLoop {
		loop.output.encodedBytes = loop.measure.bytes
	}
	return vmRegister(plannedOutput{JSONOutput{node: loop.output}, loop.measure.bytes})
}

type documentArrayMeasure struct {
	bytes, count int
}

func (measure *documentArrayMeasure) add(bytes, count int) {
	if count != 0 {
		if measure.count != 0 {
			measure.bytes++
		}
		measure.bytes += bytes
		measure.count += count
	}
}

// --- vm_lower.go ---

func (builder *documentProgramBuilder) lowerBytecodeExpr(addr uint32, entry documentInstruction, operation string, fields []outputPlanField, keys []string, operands []uint32) {
	compiled := &builder.bytecode
	node := compiled.Entries[addr]
	auxiliary := builder.entryOperands(node)
	emit := func(op vm.Opcode, destination, source uint8, immediate uint32) uint32 {
		return compiled.AppendInstruction(vm.Instr{Op: op, A: destination, B: source, K: immediate})
	}
	call := func(child uint32, reg uint8, tail bool) {
		if child != 0 {
			var direct uint8
			if tail {
				direct = 1
			}
			emit(vm.OpCall, reg, direct, child)
		}
	}
	patchJump := func(pc uint32) {
		instruction := compiled.Instruction(pc)
		instruction.K = uint32(len(compiled.Code))
		compiled.SetInstruction(pc, instruction)
	}
	switch entry.op {
	case documentRead, documentLiteral, documentOmit:
		switch entry.op {
		case documentRead:
			emit(vm.OpRead, 0, 0, auxiliary.operand)
		case documentLiteral:
			emit(vm.OpLoadConst, 0, 0, auxiliary.operand)
		case documentOmit:
			emit(vm.OpLoadOmit, 0, 0, 0)
		}
		return
	default:
		emit(vm.OpChargeEntry, 0, 0, 0)
		switch entry.op {
		case documentBranch:
			call(entry.source, 1, false)
			falseJump := emit(vm.OpJumpIfFalse, 0, 1, 0)
			call(entry.selected, 0, true)
			if entry.other != 0 {
				endJump := emit(vm.OpJump, 0, 0, 0)
				patchJump(falseJump)
				call(entry.other, 0, true)
				patchJump(endJump)
			} else {
				patchJump(falseJump)
			}
		case documentChoose:
			call(entry.source, 1, false)
			index := uint32(len(compiled.Choose))
			start := uint32(len(compiled.Choices))
			for index, key := range keys {
				compiled.Choices = append(compiled.Choices, vm.Choice{Key: builder.text(key), Target: operands[index]})
			}
			compiled.Choose = append(compiled.Choose, vm.ChooseTable{
				Choices: vm.Span{Start: start, End: uint32(len(compiled.Choices))}, Default: entry.other,
			})
			emit(vm.OpChoose, 0, 1, index)
		case documentEnum:
			call(entry.source, 1, false)
			enumJump := emit(vm.OpEnum, 0, 1, 0)
			call(entry.other, 0, true)
			patchJump(enumJump)
		case documentBind, documentInputScope, documentIndexScope, documentVisit:
			var enter, exit vm.Opcode
			var immediate uint32
			switch entry.op {
			case documentBind:
				enter, exit = vm.OpBindEnter, vm.OpBindExit
				immediate = entry.source
			case documentInputScope:
				enter, exit = vm.OpInputEnter, vm.OpInputExit
				immediate = builder.scope(entry.source, entry.selected)
			case documentIndexScope:
				enter, exit = vm.OpIndexEnter, vm.OpIndexExit
				immediate = auxiliary.slot
			case documentVisit:
				enter, exit = vm.OpVisitEnter, vm.OpVisitExit
				immediate = builder.scope(entry.source, entry.selected)
			}
			call(entry.source, 1, false)
			emit(enter, 0, 1, immediate)
			call(entry.selected, 0, true)
			emit(exit, 0, 0, 0)
		case documentExists, documentPresent, documentNot, documentLength, documentEqual:
			if node.Flags()&documentBorrowedScalar != 0 {
				emit(vm.OpBorrowEnter, 0, 0, 0)
			}
			var op vm.Opcode
			switch entry.op {
			case documentExists:
				op = vm.OpExists
			case documentPresent:
				op = vm.OpPresent
			case documentNot:
				op = vm.OpNot
			case documentLength:
				op = vm.OpLength
			case documentEqual:
				op = vm.OpEqual
			}
			if entry.op == documentEqual {
				emit(vm.OpOperandsBegin, 0, 0, 0)
				for _, child := range operands {
					call(child, 1, false)
					emit(vm.OpOperandsAdd, 0, 1, 0)
				}
			} else {
				call(entry.source, 1, false)
			}
			if node.Flags()&documentBorrowedScalar != 0 {
				emit(vm.OpBorrowExit, 0, 0, 0)
			}
			emit(op, 0, 1, 0)
		case documentArray, documentObject:
			begin, add, end := vm.OpArrayBegin, vm.OpArrayItem, vm.OpArrayEnd
			if entry.op == documentObject {
				begin, add, end = vm.OpObjectBegin, vm.OpObjectField, vm.OpObjectEnd
			}
			emit(begin, 0, 0, entry.operandLen)
			for index, child := range operands {
				call(child, 1, false)
				var immediate uint32
				if entry.op == documentObject {
					immediate = builder.field(fields[index].key, fields[index].keyBytes)
				}
				emit(add, 0, 1, immediate)
			}
			emit(end, 0, 0, 0)
		case documentLoop:
			call(entry.source, 1, false)
			body := entry.selected
			if operation == "filter" || operation == "group_runs" {
				body = entry.predicate
			}
			emit(vm.OpLoopBegin, 0, 1, builder.scope(entry.source, body))
			step := emit(vm.OpLoopStep, 0, 1, 0)
			emit(vm.OpLoopAccept, 0, 1, 0)
			emit(vm.OpJump, 0, 0, step)
			patchJump(step)
		case documentUnary:
			var guard uint32
			switch {
			case operation == "capture_native":
				guard = emit(vm.OpSkipIfNativeDisabled, 0, 0, 0)
			case operation == "native_matches" || operation == "replay_native":
				emit(vm.OpRequireNativeTarget, 0, 0, 0)
			case node.Flags()&documentRequestObject != 0:
				guard = emit(vm.OpQueryRequestObject, 0, 0, 0)
			}
			if node.Flags()&documentBorrowedScalar != 0 {
				emit(vm.OpBorrowEnter, 0, 0, 0)
			}
			call(entry.source, 1, false)
			if node.Flags()&documentBorrowedScalar != 0 {
				emit(vm.OpBorrowExit, 0, 0, 0)
			}
			emit(vm.OpUnary, 0, 1, entry.source)
			if guard != 0 {
				patchJump(guard)
			}
		case documentOperands:
			if entry.source != 0 {
				call(entry.source, 1, false)
				emit(vm.OpJoinArray, 0, 1, 0)
			} else {
				emit(vm.OpOperandsBegin, 0, 0, 0)
				for _, child := range operands {
					call(child, 1, false)
					emit(vm.OpOperandsAdd, 0, 1, 0)
				}
				var diagnostic uint32
				if operation == "integer" {
					diagnostic = uint32(len(builder.integerPaths))
					builder.integerPaths = append(builder.integerPaths, operands...)
				}
				emit(vm.OpOperandsEnd, 0, 0, diagnostic)
			}
		case documentProjection, documentFromEntries:
			call(entry.source, 1, false)
			if entry.op == documentProjection {
				emit(vm.OpProjection, 0, 1, 0)
			} else {
				emit(vm.OpFromEntries, 0, 1, 0)
			}
		case documentRemember:
			call(entry.source, 1, false)
			call(entry.selected, 2, false)
			emit(vm.OpRemember, 0, 1, 0)
		case documentPointerJoin:
			call(entry.source, 1, false)
			emit(vm.OpPointerBegin, 0, 1, 0)
			for _, child := range operands {
				call(child, 1, false)
				emit(vm.OpPointerAppend, 0, 1, 0)
			}
			emit(vm.OpPointerEnd, 0, 0, 0)
		case documentStreamEffect:
			call(entry.source, 1, false)
			switch operation {
			case "resolve_item", "require_disposition", "read_delivered_item":
				emit(vm.OpStreamEffect, 0, 1, 0)
			default:
				open := emit(vm.OpStreamEffectOpen, 0, 1, 0)
				call(entry.selected, 2, false)
				emit(vm.OpStreamEffectClose, 0, 2, 0)
				patchJump(open)
			}
		case documentKernel:
			switch operation {
			case "index_values":
				emit(vm.OpIndexValues, 0, 0, 0)
			case "index_size":
				emit(vm.OpIndexSize, 0, 0, auxiliary.slot)
			case "index":
				emit(vm.OpItemIndex, 0, 0, 0)
			case "is_carrier":
				emit(vm.OpIsCarrier, 0, 0, entry.source)
			}
		}
		emit(vm.OpCheckResult, 0, 0, 0)
	}
	emit(vm.OpReturn, 0, 0, 0)
}

func (builder *documentProgramBuilder) scope(source, body uint32) uint32 {
	index := uint32(len(builder.scopes))
	builder.scopes = append(builder.scopes, documentScopeOperands{source, body})
	return index
}

// --- vm_program.go ---

const (
	documentCanonicalFields uint16 = 1 << iota
	documentBorrowedScalar
	documentRequestObject
	documentCapture
	documentSourceCapture
	documentRecursion
	documentNativeTarget
	documentRequired
	documentStreamIndex
	documentEnumDefault
)

type documentScopeOperands struct {
	source, body uint32
}

type documentRootBinding struct {
	address, slots uint32
}

type documentEntryAuxiliary struct {
	operand, detail, slot uint32
}

type documentProgramBuilder struct {
	*documentExecutable
	texts, paths, pointers, fields map[string]uint32
	operations, readSources        map[string]uint8
	scratch                        documentLoweringScratch
}

type documentLoweringScratch struct {
	code     []documentInstruction
	children []uint32
	plans    []*compiledOutputPlan
	entries  map[*compiledOutputPlan]uint32
	cases    map[uint32][]string
}

func newDocumentProgramBuilder() *documentProgramBuilder {
	return &documentProgramBuilder{
		documentExecutable: &documentExecutable{
			bytecode:    vm.Program{Entries: []vm.Entry{{}}, Texts: []string{""}, Paths: []vm.Path{{}}, Pointers: []vm.Span{{}}},
			readSources: []string{""},
		},
		texts: map[string]uint32{}, paths: map[string]uint32{}, pointers: map[string]uint32{}, fields: map[string]uint32{},
		operations: map[string]uint8{}, readSources: map[string]uint8{"": 0},
	}
}

func (builder *documentProgramBuilder) reserve(entries, instructions int) {
	builder.bytecode.Entries = slices.Grow(builder.bytecode.Entries, entries)
	builder.bytecode.Code = slices.Grow(builder.bytecode.Code, instructions)
}

func (builder *documentProgramBuilder) appendProgram(base uint32, code []documentInstruction, children []uint32, plans []*compiledOutputPlan, cases map[uint32][]string) {
	builder.bytecode.Entries = slices.Grow(builder.bytecode.Entries, len(plans)-1)
	for index, plan := range plans[1:] {
		addr := base + uint32(index+1)
		entry := code[index+1]
		builder.bytecode.Entries = append(builder.bytecode.Entries, builder.entry(plan, entry))
		fields, _ := plan.readCollections()
		builder.lowerBytecodeExpr(addr, entry, plan.expression.op, fields, cases[addr], children[entry.firstOperand:entry.firstOperand+entry.operandLen])
	}
}

func (builder *documentProgramBuilder) finish() {
	program := builder.documentExecutable
	program.specializeLeaves()
	program.bytecode.Code = compactDocumentSlice(program.bytecode.Code)
	program.bytecode.Entries = compactDocumentSlice(program.bytecode.Entries)
	program.bytecode.Texts = compactDocumentSlice(program.bytecode.Texts)
	program.bytecode.Paths = compactDocumentSlice(program.bytecode.Paths)
	program.details = compactDocumentSlice(program.details)
	program.auxiliary = compactDocumentSlice(program.auxiliary)
	slices.SortFunc(program.rootBindings, func(left, right documentRootBinding) int {
		return compareDocumentAddress(left.address, right.address)
	})
}

func (program *documentExecutable) specializeLeaves() {
	bytecode := &program.bytecode
	// Pass 1: fuse OpEqualLeaves inside equal(leaf, leaf) entries first so Pass 2
	// can recognize calls to equal(leaf, leaf) entries.
	for pc := uint32(0); pc+1 < uint32(len(bytecode.Code)); pc++ {
		ins := bytecode.Instruction(pc)
		next := bytecode.Instruction(pc + 1)
		if ins.Op == vm.OpBorrowEnter && next.Op == vm.OpOperandsBegin && program.isScalarLeafPair(pc) {
			ins.Op = vm.OpEqualLeaves
			bytecode.SetInstruction(pc, ins)
		}
	}
	// Pass 2: fuse leaf calls, equal(leaf, leaf) calls, and exists/present(leaf) calls.
	for pc := uint32(0); pc+1 < uint32(len(bytecode.Code)); pc++ {
		ins := bytecode.Instruction(pc)
		next := bytecode.Instruction(pc + 1)
		if ins.Op == vm.OpChargeEntry && next.Op == vm.OpCall && program.leafEntry(next.K) {
			ins.Op = vm.OpChargeLeaf
			bytecode.SetInstruction(pc, ins)
			continue
		}
		if ins.Op != vm.OpCall {
			continue
		}
		if program.leafEntry(ins.K) {
			switch next.Op {
			case vm.OpObjectField:
				ins.Op = vm.OpLeafField
			case vm.OpArrayItem:
				ins.Op = vm.OpLeafItem
			case vm.OpJumpIfFalse:
				ins.Op = vm.OpLeafBranch
			default:
				ins.Op = vm.OpLeafCall
			}
			bytecode.SetInstruction(pc, ins)
			continue
		}
		if program.isEqualLeavesEntry(ins.K) {
			if next.Op == vm.OpJumpIfFalse {
				ins.Op = vm.OpEqualLeavesBranch
			} else {
				ins.Op = vm.OpCallEqualLeaves
			}
			bytecode.SetInstruction(pc, ins)
			continue
		}
		if op := program.leafPresenceEntry(ins.K); op != 0 {
			if next.Op == vm.OpJumpIfFalse {
				if op == vm.OpCallLeafExists {
					op = vm.OpLeafExistsBranch
				} else {
					op = vm.OpLeafPresentBranch
				}
			}
			ins.Op = op
			bytecode.SetInstruction(pc, ins)
		}
	}
	// Pass 3: fuse calls to not(equal(leaf, leaf)) entries (and + OpJumpIfFalse).
	for pc := uint32(0); pc+1 < uint32(len(bytecode.Code)); pc++ {
		ins := bytecode.Instruction(pc)
		if ins.Op != vm.OpCall {
			continue
		}
		if program.isNotEqualLeavesEntry(ins.K) {
			next := bytecode.Instruction(pc + 1)
			if next.Op == vm.OpJumpIfFalse {
				ins.Op = vm.OpNotEqualLeavesBranch
			} else {
				ins.Op = vm.OpCallNotEqualLeaves
			}
			bytecode.SetInstruction(pc, ins)
		}
	}
}

func (program *documentExecutable) isNotEqualLeavesEntry(address uint32) bool {
	code := &program.bytecode
	pc := code.Entries[address].PC
	if pc+4 >= uint32(len(code.Code)) {
		return false
	}
	first := code.Instruction(pc)
	second := code.Instruction(pc + 1)
	return first.Op == vm.OpChargeEntry &&
		second.Op == vm.OpCallEqualLeaves &&
		code.Instruction(pc+2).Op == vm.OpNot &&
		code.Instruction(pc+3).Op == vm.OpCheckResult &&
		code.Instruction(pc+4).Op == vm.OpReturn
}

func (program *documentExecutable) isEqualLeavesEntry(address uint32) bool {
	code := &program.bytecode
	pc := code.Entries[address].PC
	return pc+10 < uint32(len(code.Code)) &&
		code.Instruction(pc).Op == vm.OpChargeEntry &&
		code.Instruction(pc+1).Op == vm.OpEqualLeaves &&
		code.Instruction(pc+9).Op == vm.OpCheckResult &&
		code.Instruction(pc+10).Op == vm.OpReturn
}

func (program *documentExecutable) leafPresenceEntry(address uint32) vm.Opcode {
	code := &program.bytecode
	pc := code.Entries[address].PC
	if pc+4 >= uint32(len(code.Code)) {
		return 0
	}
	// Pattern A (no borrow): OpChargeLeaf, OpCall(leaf), OpExists|OpPresent, OpCheckResult, OpReturn
	// (or OpChargeEntry, OpCall(leaf), ...)
	first := code.Instruction(pc)
	second := code.Instruction(pc + 1)
	if (first.Op == vm.OpChargeEntry || first.Op == vm.OpChargeLeaf) &&
		(second.Op == vm.OpCall || second.Op == vm.OpLeafCall) && program.leafEntry(second.K) &&
		code.Instruction(pc+3).Op == vm.OpCheckResult && code.Instruction(pc+4).Op == vm.OpReturn {
		switch code.Instruction(pc + 2).Op {
		case vm.OpExists:
			return vm.OpCallLeafExists
		case vm.OpPresent:
			return vm.OpCallLeafPresent
		}
	}
	// Pattern B (borrowed): OpChargeEntry, OpBorrowEnter, OpCall(leaf), OpBorrowExit, OpExists|OpPresent, OpCheckResult, OpReturn
	if pc+6 < uint32(len(code.Code)) &&
		first.Op == vm.OpChargeEntry &&
		second.Op == vm.OpBorrowEnter &&
		(code.Instruction(pc+2).Op == vm.OpCall || code.Instruction(pc+2).Op == vm.OpLeafCall) && program.leafEntry(code.Instruction(pc+2).K) &&
		code.Instruction(pc+3).Op == vm.OpBorrowExit &&
		code.Instruction(pc+5).Op == vm.OpCheckResult && code.Instruction(pc+6).Op == vm.OpReturn {
		switch code.Instruction(pc + 4).Op {
		case vm.OpExists:
			return vm.OpCallLeafExists
		case vm.OpPresent:
			return vm.OpCallLeafPresent
		}
	}
	return 0
}

func (program *documentExecutable) isScalarLeafPair(pc uint32) bool {
	code := &program.bytecode
	if pc+7 >= uint32(len(code.Code)) || code.Instruction(pc+3).Op != vm.OpOperandsAdd || code.Instruction(pc+5).Op != vm.OpOperandsAdd ||
		code.Instruction(pc+6).Op != vm.OpBorrowExit || code.Instruction(pc+7).Op != vm.OpEqual {
		return false
	}
	left, right := code.Instruction(pc+2), code.Instruction(pc+4)
	return left.Op == vm.OpCall && right.Op == vm.OpCall && program.leafEntry(left.K) && program.leafEntry(right.K)
}

func (program *documentExecutable) leafEntry(address uint32) bool {
	switch program.bytecode.Instruction(program.bytecode.Entries[address].PC).Op {
	case vm.OpRead, vm.OpLoadConst, vm.OpLoadOmit:
		return true
	}
	return false
}

func compactDocumentSlice[T any](items []T) []T {
	if cap(items)-len(items) > max(len(items)/8, 32) {
		return slices.Clone(items)
	}
	return slices.Clip(items)
}

func (builder *documentProgramBuilder) text(value string) uint32 {
	if value == "" {
		return 0
	}
	if index := builder.texts[value]; index != 0 {
		return index
	}
	value = strings.Clone(value)
	index := uint32(len(builder.bytecode.Texts))
	builder.texts[value] = index
	builder.bytecode.Texts = append(builder.bytecode.Texts, value)
	return index
}

func (builder *documentProgramBuilder) diagnosticPath(path string) uint32 {
	if path == "" {
		return 0
	}
	if index := builder.paths[path]; index != 0 {
		return index
	}
	var parent uint32
	suffix := path
	if offset := strings.LastIndexByte(path, '/'); offset > 0 {
		parent = builder.diagnosticPath(path[:offset])
		suffix = path[offset:]
	}
	index := uint32(len(builder.bytecode.Paths))
	builder.bytecode.Paths = append(builder.bytecode.Paths, vm.Path{Parent: parent, Suffix: builder.text(suffix), Length: uint32(len(path))})
	builder.paths[path] = index
	return index
}

func (builder *documentProgramBuilder) pointer(parts []string) uint32 {
	if len(parts) == 0 {
		return 0
	}
	var key strings.Builder
	for _, segment := range parts {
		key.WriteByte('/')
		key.WriteString(escapePointer(segment))
	}
	if index := builder.pointers[key.String()]; index != 0 {
		return index
	}
	index := uint32(len(builder.bytecode.Pointers))
	start := uint32(len(builder.bytecode.Segments))
	for _, segment := range parts {
		builder.bytecode.Segments = append(builder.bytecode.Segments, builder.bytecode.Texts[builder.text(segment)])
		builder.coreSegments = append(builder.coreSegments, compileCorePointerPart(segment))
	}
	builder.bytecode.Pointers = append(builder.bytecode.Pointers, vm.Span{Start: start, End: uint32(len(builder.bytecode.Segments))})
	builder.pointers[key.String()] = index
	return index
}

func (program *documentExecutable) corePath(pointer uint32) coreSlotPath {
	span := program.bytecode.Pointers[pointer]
	return coreSlotPath{parts: program.coreSegments[span.Start:span.End], text: program.bytecode.Segments[span.Start:span.End]}
}

func (builder *documentProgramBuilder) field(key string, size int) uint32 {
	if index, ok := builder.fields[key]; ok {
		return index
	}
	index := uint32(len(builder.fieldKeys))
	key = builder.bytecode.Texts[builder.text(key)]
	builder.fieldKeys = append(builder.fieldKeys, makeDocumentFieldOperand(key, size))
	builder.fields[key] = index
	return index
}

func documentWord(pool *[]string, lookup map[string]uint8, value string) uint8 {
	if index, ok := lookup[value]; ok {
		return index
	}
	index := uint8(len(*pool))
	lookup[value] = index
	*pool = append(*pool, value)
	return index
}

func (builder *documentProgramBuilder) entry(plan *compiledOutputPlan, code documentInstruction) vm.Entry {
	expression := &plan.expression.expressionOperands
	operation := documentWord(&builder.documentExecutable.operations, builder.operations, expression.op)
	var source uint8
	var operand, detail uint32
	switch expression.op {
	case "literal":
		operand = builder.text(expression.value.raw)
	case "read", "sort", "associate":
		operand = builder.pointer(expression.pointer)
		if expression.op == "read" {
			source = documentWord(&builder.documentExecutable.readSources, builder.readSources, expression.from)
		}
	case "with_index":
		operand = uint32(plan.indexSlots)
	case "keys", "type":
		if plan.hasRequestObjectSource {
			operand = code.source
		}
	default:
		operand = builder.text(expression.literalText)
	}
	if expression.expressionDetails != nil {
		detail = uint32(len(builder.details) + 1)
		builder.details = append(builder.details, *expression.expressionDetails)
	}
	var flags uint16
	for _, value := range [...]struct {
		set  bool
		flag uint16
	}{
		{plan.hasCanonicalFields, documentCanonicalFields}, {plan.borrowsScalarInput, documentBorrowedScalar},
		{plan.hasRequestObjectSource, documentRequestObject}, {plan.hasCapture, documentCapture},
		{plan.hasSourceCapture, documentSourceCapture}, {plan.hasRecursion, documentRecursion},
		{plan.hasNativeTarget, documentNativeTarget}, {expression.isRequired, documentRequired},
		{expression.isStreamIndex, documentStreamIndex}, {code.op == documentEnum && code.other != 0, documentEnumDefault},
	} {
		if value.set {
			flags |= value.flag
		}
	}
	auxiliary := detail != 0 || expression.storageSlot != 0
	if auxiliary {
		entry := documentEntryAuxiliary{operand, detail, uint32(expression.storageSlot)}
		operand = uint32(len(builder.auxiliary))
		builder.auxiliary = append(builder.auxiliary, entry)
	}
	return vm.MakeEntry(uint32(len(builder.bytecode.Code)), builder.diagnosticPath(expression.path), operand,
		flags, operation, source, expression.requestField, plan.rootObjectReads, plan.itemObjectReads, auxiliary)
}

func (program *documentExecutable) bindingCount(root uint32) uint32 {
	bindings := program.rootBindings
	n := len(bindings)
	if n == 0 {
		return 0
	}
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if bindings[mid].address < root {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < n && bindings[lo].address == root {
		return bindings[lo].slots
	}
	return 0
}

func compareDocumentAddress(left, right uint32) int {
	if left < right {
		return -1
	}
	if left > right {
		return 1
	}
	return 0
}

func (program *documentExecutable) path(addr uint32) string {
	return program.pathText(program.bytecode.Entries[addr].Path)
}

func (program *documentExecutable) pathText(id uint32) string {
	path := program.bytecode.Paths[id]
	if path.Parent == 0 {
		return program.bytecode.Texts[path.Suffix]
	}
	var text strings.Builder
	text.Grow(int(path.Length))
	program.writePath(&text, id)
	return text.String()
}

func (program *documentExecutable) writePath(text *strings.Builder, id uint32) {
	path := program.bytecode.Paths[id]
	if path.Parent != 0 {
		program.writePath(text, path.Parent)
	}
	text.WriteString(program.bytecode.Texts[path.Suffix])
}

func (program *documentExecutable) checkBuffer(state *evaluation, id uint32, size int) error {
	if size <= state.budget.limits.BufferBytes {
		return nil
	}
	return state.checkWorkBuffer(program.pathText(id), size)
}

func (program *documentExecutable) operation(node vm.Entry) string {
	return program.operations[node.Operation()]
}

func (program *documentExecutable) readSource(node vm.Entry) string {
	return program.readSources[node.Source()]
}

func (program *documentExecutable) entryOperands(node vm.Entry) documentEntryAuxiliary {
	if node.HasAuxiliary() {
		return program.auxiliary[node.Operand]
	}
	return documentEntryAuxiliary{operand: node.Operand}
}

func (program *documentExecutable) operandsAt(addr uint32) expressionOperands {
	if addr == 0 {
		return expressionOperands{}
	}
	node := program.bytecode.Entries[addr]
	return program.unpack(node)
}

func (program *documentExecutable) unpack(node vm.Entry) expressionOperands {
	auxiliary := program.entryOperands(node)
	operands := expressionOperands{
		op: program.operation(node), from: program.readSource(node), site: program, sitePath: node.Path,
		storageSlot: int(auxiliary.slot), requestField: node.RequestField(),
		isRequired: node.Flags()&documentRequired != 0, isStreamIndex: node.Flags()&documentStreamIndex != 0,
	}
	if auxiliary.detail != 0 {
		operands.expressionDetails = &program.details[auxiliary.detail-1]
	}
	switch operands.op {
	case "literal":
		operands.value = Value{raw: program.bytecode.Texts[auxiliary.operand]}
	case "read", "sort", "associate":
		span := program.bytecode.Pointers[auxiliary.operand]
		operands.pointer = program.bytecode.Segments[span.Start:span.End:span.End]
	case "with_index", "keys", "type":
	default:
		operands.literalText = program.bytecode.Texts[auxiliary.operand]
	}
	return operands
}

func (program *documentExecutable) readOperands(node vm.Entry, pointer uint32) expressionOperands {
	span := program.bytecode.Pointers[pointer]
	return expressionOperands{
		op: "read", from: program.readSource(node), site: program, sitePath: node.Path,
		storageSlot: int(program.entryOperands(node).slot), requestField: node.RequestField(), isRequired: node.Flags()&documentRequired != 0,
		pointer: program.bytecode.Segments[span.Start:span.End:span.End],
	}
}

// --- vm_tape.go ---

type vmTape struct {
	program  *documentExecutable
	items    []vmTapeItem
	groups   []vmTapeGroup
	runtime  *vmRuntime
	reader   coreReadContext
	buffer   []byte
	direct   vmDirectWriter
	renderer slotFrameRenderer
	bindings [24]JSONOutput
}

type vmTapeItem struct {
	value vmVal
	key   uint32
	next  uint32
}

type vmTapeGroup struct {
	first, last uint32
	count       int
}

func (tape *vmTape) reset() {
	tape.program = nil
	tape.reader = coreReadContext{}
	tape.items = recycleVMStack(tape.items)
	tape.groups = recycleVMStack(tape.groups)
	tape.direct = vmDirectWriter{}
	tape.renderer.clear()
	clear(tape.bindings[:])
	if cap(tape.buffer) > 16<<10 {
		tape.buffer = nil
	} else {
		tape.buffer = tape.buffer[:0]
	}
}

func (tape *vmTape) initBindings(program *documentExecutable, root uint32, state *evaluation) {
	count := int(program.bindingCount(root))
	if count == 0 {
		state.bindings = nil
		return
	}
	if count <= len(tape.bindings) {
		clear(tape.bindings[:count])
		state.bindings = tape.bindings[:count]
	} else {
		state.bindings = make([]JSONOutput, count)
	}
	if state.capture != nil && len(state.capture.bindings) < count {
		state.capture.bindings = make([]nativeLocation, count)
	}
}

func (tape *vmTape) group() uint32 {
	tape.groups = append(tape.groups, vmTapeGroup{})
	return uint32(len(tape.groups))
}

func (tape *vmTape) add(group, key uint32, value vmVal) int {
	tape.items = append(tape.items, vmTapeItem{value: value, key: key})
	position := uint32(len(tape.items))
	list := &tape.groups[group-1]
	separator := 0
	if list.last == 0 {
		list.first = position
	} else {
		separator = 1
		tape.items[list.last-1].next = position
	}
	list.last = position
	list.count++
	return separator
}

func vmContainer(tag vmTag, group uint32, size int) vmVal {
	return vmVal{word: uint64(group)<<40 | uint64(size)<<vmValueSizeShift | uint64(tag)}
}

func (value vmVal) isContainer() bool { return value.tag() == vmObject || value.tag() == vmArray }

func (tape *vmTape) container(value vmVal) vmTapeGroup { return tape.groups[(value.word>>40)-1] }

func (tape *vmTape) item(position uint32) vmTapeItem { return tape.items[position-1] }

func (tape *vmTape) concat(values []vmVal, limit int, cache *semanticCache) (vmVal, error) {
	group, size := tape.group(), 2
	for _, value := range values {
		var err error
		size, err = tape.appendArray(group, size, value, cache)
		if err != nil {
			return vmVal{}, err
		}
		if count := tape.groups[group-1].count; count > limit {
			return vmVal{}, resourceFailure("evaluation", "nodes", limit, count)
		}
	}
	return vmContainer(vmArray, group, size), nil
}

func (tape *vmTape) appendArray(group uint32, size int, value vmVal, cache *semanticCache) (int, error) {
	if value.tag() == vmArray {
		for position := tape.container(value).first; position != 0; {
			item := tape.item(position)
			size += tape.add(group, 0, item.value) + item.value.bytes()
			position = item.next
		}
		return size, nil
	}
	items, err := newScalarArrayReader(tape.output(value))
	if err != nil {
		return size, err
	}
	for item, more := items.next(); more; item, more = items.next() {
		child := vmRegister(plannedOutput{item, normalizedOutputBytes(item)}).normalized(cache)
		size += tape.add(group, 0, child) + child.bytes()
	}
	return size, nil
}

func (value vmVal) normalized(cache *semanticCache) vmVal {
	if value.tag() != vmSpan {
		return value
	}
	return vmRegister((plannedOutput{output: value.scalarOutput(), bytes: value.bytes()}).normalizeForContainer(cache))
}

func (tape *vmTape) output(value vmVal) JSONOutput {
	if value.tag() == vmCore {
		return tape.coreOutput(value)
	}
	if !value.isContainer() {
		return value.scalarOutput()
	}
	group := tape.container(value)
	node := &jsonOutputNode{object: value.tag() == vmObject, hasCanonicalKeys: true, hasSortedFields: true, encodedBytes: value.bytes()}
	if node.object {
		node.fields = make([]jsonOutputField, 0, group.count)
	} else {
		node.items = make([]JSONOutput, 0, group.count)
	}
	for position := group.first; position != 0; {
		item := tape.item(position)
		child := tape.output(item.value)
		if node.object {
			node.appendDirectField(jsonOutputField{tape.program.fieldKeys[item.key].key, child})
		} else {
			node.appendDirectItem(child)
		}
		position = item.next
	}
	return JSONOutput{node: node}
}

func (tape *vmTape) objectField(value vmVal, key string) vmVal {
	for position := tape.container(value).first; position != 0; {
		item := tape.item(position)
		if tape.program.fieldKeys[item.key].key == key {
			return item.value
		}
		position = item.next
	}
	return vmVal{}
}

func (tape *vmTape) merge(plan *expressionOperands, values []vmVal) (vmVal, bool, error) {
	nonEmptyCount := 0
	nonEmptyIndex := -1
	for index, value := range values {
		switch value.tag() {
		case vmObject:
			if tape.container(value).count != 0 {
				nonEmptyCount++
				nonEmptyIndex = index
			}
		case vmSpan:
			if value.raw != "{}" {
				return vmVal{}, false, nil
			}
		default:
			return vmVal{}, false, nil
		}
	}
	if nonEmptyCount == 0 {
		return vmRegister(plannedLeaf(Value{raw: "{}"})), true, nil
	}
	if nonEmptyCount == 1 {
		return values[nonEmptyIndex], true, nil
	}
	var local [16]vmTapeItem
	fields := local[:0]
	for _, value := range values {
		if value.tag() != vmObject {
			continue
		}
		for position := tape.container(value).first; position != 0; {
			item := tape.item(position)
			position = item.next
			index, found := slices.BinarySearchFunc(fields, item.key, func(field vmTapeItem, key uint32) int {
				return strings.Compare(tape.program.fieldKeys[field.key].key, tape.program.fieldKeys[key].key)
			})
			if found {
				switch plan.policy {
				case "reject":
					return vmVal{}, true, fmt.Errorf("%s: conflicting merge field %q", plan.diagnosticPath(), tape.program.fieldKeys[item.key].key)
				case "first":
					continue
				}
				fields[index] = item
			} else {
				fields = slices.Insert(fields, index, item)
			}
		}
	}
	group, bytes := tape.group(), 2
	for _, item := range fields {
		bytes += tape.add(group, item.key, item.value) + tape.program.fieldKeys[item.key].keyBytes + 1 + item.value.bytes()
	}
	return vmContainer(vmObject, group, bytes), true, nil
}

func (tape *vmTape) readPointer(value vmVal, pointer []string, reader *valueReader, objects *planObjectReader) (vmVal, error) {
	for len(pointer) != 0 {
		switch value.tag() {
		case vmObject:
			value = tape.objectField(value, pointer[0])
		case vmArray:
			group := tape.container(value)
			index, err := coreArrayIndex(pointer[0], group.count)
			if err != nil || index < 0 {
				return vmVal{}, err
			}
			position := group.first
			for range index {
				position = tape.item(position).next
			}
			value = tape.item(position).value
		default:
			return coreFallbackSlot(readOutputPointerWithObjectReader(tape.output(value), pointer, reader, objects))
		}
		pointer = pointer[1:]
	}
	return value, nil
}

func (tape *vmTape) visit(value vmVal, meter *valueTokenMeter) error {
	if value.tag() == vmCore {
		return meter.visitOutput(tape.coreOutput(value))
	}
	if !value.isContainer() {
		if value.tag() == vmText || value.tag() == vmInteger || value.tag() == vmTrue || value.tag() == vmFalse || value.tag() == vmNull {
			return meter.consume(0)
		}
		return meter.visitOutput(value.scalarOutput())
	}
	if err := meter.consume(1); err != nil {
		return err
	}
	for position := tape.container(value).first; position != 0; {
		item := tape.item(position)
		if value.tag() == vmObject {
			if err := meter.consume(0); err != nil {
				return err
			}
		}
		if err := tape.visit(item.value, meter); err != nil {
			return err
		}
		position = item.next
	}
	return meter.consume(-1)
}

func (tape *vmTape) collect(ctx context.Context, parts *jsonOutputParts, value vmVal, schema *wireSchemaPlan) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if value.tag() == vmCore {
		return parts.collectSchema(ctx, tape.coreOutput(value), schema)
	}
	if !value.isContainer() {
		if parts.writer != nil && (value.tag() == vmText || value.tag() == vmInteger) &&
			(parts.writerLimit == 0 || value.bytes() <= parts.writerLimit-parts.bytes) {
			raw := parts.writer.scalar(value)
			parts.bytes += len(raw)
			if parts.meterErr == nil {
				parts.meterToken(0)
				if parts.meterErr == nil {
					if check := parts.forward; check != nil && check.valid {
						if schema != nil {
							if value.tag() == vmText && len(schema.enum) == 0 && (schema.kind == AnyType || schema.kind == StringType) && utf8.ValidString(value.raw) {
								// Plain valid UTF-8 text emitted via appendVMString satisfies StringType/AnyType.
							} else if value.tag() == vmInteger && len(schema.enum) == 0 && (schema.kind == AnyType || schema.kind == IntegerType || schema.kind == NumberType) {
								// Exact int64 satisfies IntegerType/NumberType/AnyType.
							} else {
								check.value(schema, raw, parts.trace, parts.region)
							}
						}
						if check.valid && check.traversal.advance() != nil {
							check.valid = false
						}
					}
				}
			}
			return nil
		}
		return parts.collectSchema(ctx, value.scalarOutput(), schema)
	}
	isObject := value.tag() == vmObject
	open, close, kind := "[", "]", ArrayType
	if isObject {
		open, close, kind = "{", "}", ObjectType
	}
	shape := parts.forward.container(schema, kind)
	if err := parts.add(open); err != nil {
		return err
	}
	parts.meterToken(1)
	group := tape.container(value)
	for position := group.first; position != 0; {
		item := tape.item(position)
		if position != group.first {
			if err := parts.add(","); err != nil {
				return err
			}
		}
		var child *wireSchemaPlan
		if isObject {
			field := tape.program.fieldKeys[item.key]
			child = parts.forward.member(&shape, field.key)
			parts.meterToken(0)
			err := tape.writeKey(parts, field)
			if err != nil {
				return err
			}
		} else if schema != nil {
			child = schema.items
		}
		if err := tape.collect(ctx, parts, item.value, child); err != nil {
			return err
		}
		position = item.next
	}
	if isObject {
		parts.forward.closeObject(shape)
	}
	parts.meterToken(-1)
	return parts.add(close)
}

func (tape *vmTape) writeKey(parts *jsonOutputParts, field documentFieldOperands) error {
	if field.quotedKeyColon != "" {
		return parts.add(field.quotedKeyColon)
	}
	if err := parts.add(StringValue(field.key).raw); err != nil {
		return err
	}
	return parts.add(":")
}

func (tape *vmTape) write(ctx context.Context, value vmVal, parts *jsonOutputParts, schema *wireSchemaPlan) (Value, error) {
	if !value.isContainer() {
		return Value{}, fmt.Errorf("expected VM output container")
	}
	writer := vmWireWriter{scratch: tape.runtime != nil && value.bytes() <= 16<<10}
	if writer.scratch {
		writer.buffer = tape.buffer[:0]
	}
	reserve := value.bytes()
	if parts.writerLimit != 0 && reserve > parts.writerLimit {
		reserve = 0
	}
	writer.grow(reserve)
	parts.writer = &writer
	err := tape.collect(ctx, parts, value, schema)
	if err == nil {
		err = ctx.Err()
	}
	parts.writer = nil
	if err != nil {
		if writer.scratch {
			tape.buffer = writer.buffer[:0]
		}
		return Value{}, err
	}
	if parts.writerLimit != 0 && parts.bytes > parts.writerLimit {
		if writer.scratch {
			tape.buffer = writer.buffer[:0]
		}
		return Value{}, nil
	}
	result := Value{raw: writer.finish()}
	if writer.scratch {
		tape.buffer = writer.buffer[:0]
	}
	parts.emitted = spanIdentity(result.raw)
	return result, nil
}

type vmWireWriter struct {
	owned   strings.Builder
	buffer  []byte
	scratch bool
}

func (writer *vmWireWriter) grow(size int) {
	if writer.scratch {
		writer.buffer = slices.Grow(writer.buffer, size)
	} else if size > 0 {
		writer.owned.Grow(size)
	}
}

func (writer *vmWireWriter) write(raw string) {
	if writer.scratch {
		writer.buffer = append(writer.buffer, raw...)
	} else {
		writer.owned.WriteString(raw)
	}
}

func (writer *vmWireWriter) finish() string {
	if writer.scratch {
		return string(writer.buffer)
	}
	return writer.owned.String()
}

func (writer *vmWireWriter) scalar(value vmVal) string {
	length := value.bytes()
	if writer.scratch {
		start := len(writer.buffer)
		writer.buffer = appendVMScalar(writer.buffer, value)
		return unsafe.String(unsafe.SliceData(writer.buffer[start:]), len(writer.buffer)-start)
	}
	if length <= 256 {
		var local [256]byte
		start := writer.owned.Len()
		writer.owned.Write(appendVMScalar(local[:0], value))
		return writer.owned.String()[start:]
	}
	if value.tag() == vmText && utf8.ValidString(value.raw) && plainJSONString(value.raw) {
		start := writer.owned.Len()
		writer.owned.WriteByte('"')
		writer.owned.WriteString(value.raw)
		writer.owned.WriteByte('"')
		return writer.owned.String()[start:]
	}
	start := writer.owned.Len()
	writer.owned.WriteString(value.scalarOutput().value.raw)
	return writer.owned.String()[start:]
}

func appendVMScalar(buffer []byte, value vmVal) []byte {
	switch value.tag() {
	case vmInteger:
		return strconv.AppendInt(buffer, int64(value.word)>>9, 10)
	case vmText:
		if utf8.ValidString(value.raw) {
			return appendVMString(buffer, value.raw)
		}
	}
	return append(buffer, value.scalarOutput().value.raw...)
}

func appendVMString(buffer []byte, text string) []byte {
	const hex = "0123456789abcdef"
	buffer = append(buffer, '"')
	start := 0
	for offset := 0; offset < len(text); offset++ {
		character := text[offset]
		width := 1
		var escaped string
		switch character {
		case '"':
			escaped = `\"`
		case '\\':
			escaped = `\\`
		case '\n':
			escaped = `\n`
		case '\r':
			escaped = `\r`
		case '\t':
			escaped = `\t`
		case '\xe2':
			if strings.HasPrefix(text[offset:], "\u2028") {
				escaped, width = `\u2028`, 3
			} else if strings.HasPrefix(text[offset:], "\u2029") {
				escaped, width = `\u2029`, 3
			}
		default:
			if character < 0x20 || character == '<' || character == '>' || character == '&' {
				buffer = append(buffer, text[start:offset]...)
				buffer = append(buffer, '\\', 'u', '0', '0', hex[character>>4], hex[character&15])
				start = offset + 1
			}
		}
		if escaped != "" {
			buffer = append(buffer, text[start:offset]...)
			buffer = append(buffer, escaped...)
			start = offset + width
			offset += width - 1
		}
	}
	buffer = append(buffer, text[start:]...)
	return append(buffer, '"')
}

// --- vm_value.go ---

type vmTag uint8

const (
	vmOmit vmTag = iota
	vmSpan
	vmTree
	vmNull
	vmFalse
	vmTrue
	vmInteger
	vmText
	vmObject
	vmArray
	vmCore
	vmDirect
)

func vmDirectValue(size int) vmVal {
	return vmVal{word: uint64(size)<<vmValueSizeShift | uint64(vmDirect)}
}

type vmVal struct {
	raw  string
	ref  unsafe.Pointer
	word uint64
}

const vmValueSizeShift = 8

func (value vmVal) tag() vmTag   { return vmTag(value.word & 15) }
func (value vmVal) size() int    { return int(value.word >> vmValueSizeShift) }
func (value vmVal) absent() bool { return value.tag() == vmOmit }

func vmRegister(value plannedOutput) vmVal {
	output := value.output
	word := uint64(value.bytes) << vmValueSizeShift
	if output.node != nil {
		return vmVal{ref: unsafe.Pointer(output.node), word: word | uint64(vmTree)}
	}
	if output.value.IsZero() {
		return vmVal{word: word}
	}
	if output.leafFacts == nil && output.rawOrigin == 0 && !output.embeddedRoot {
		switch output.value.raw {
		case "null":
			return vmVal{word: word | uint64(vmNull)}
		case "true":
			return vmVal{word: word | uint64(vmTrue)}
		case "false":
			return vmVal{word: word | uint64(vmFalse)}
		}
	}
	word |= uint64(vmSpan) | uint64(output.rawOrigin)<<4
	if output.embeddedRoot {
		word |= 1 << 6
	}
	return vmVal{raw: output.value.raw, ref: unsafe.Pointer(output.leafFacts), word: word}
}

func vmBoolean(value bool) vmVal {
	if value {
		return vmVal{word: 4<<vmValueSizeShift | uint64(vmTrue)}
	}
	return vmVal{word: 5<<vmValueSizeShift | uint64(vmFalse)}
}

func vmRawScalar(raw string) vmVal {
	if raw == "" {
		return vmVal{}
	}
	switch raw {
	case "null":
		return vmVal{word: 4<<vmValueSizeShift | uint64(vmNull)}
	case "true":
		return vmVal{word: 4<<vmValueSizeShift | uint64(vmTrue)}
	case "false":
		return vmVal{word: 5<<vmValueSizeShift | uint64(vmFalse)}
	}
	return vmVal{raw: raw, word: uint64(len(raw))<<vmValueSizeShift | uint64(vmSpan)}
}

func vmInt(value int64) vmVal {
	var local [20]byte
	if value >= -(1<<54) && value < 1<<54 {
		digits := strconv.AppendInt(local[:0], value, 10)
		return vmVal{word: uint64(value)<<9 | uint64(len(digits))<<4 | uint64(vmInteger)}
	}
	return vmRegister(plannedLeaf(coreInteger(value)))
}

func vmString(text string) vmVal {
	return vmVal{raw: text, word: uint64(vmStringBytes(text))<<vmValueSizeShift | uint64(vmText)}
}

func vmStringBytes(text string) int {
	if plainJSONString(text) {
		return len(text) + 2
	}
	size := jsonStringBytes(text)
	if utf8.ValidString(text) {
		size += 4 * (strings.Count(text, "\b") + strings.Count(text, "\f"))
	}
	return size
}

func (value vmVal) bytes() int {
	switch value.tag() {
	case vmInteger:
		return int(value.word>>4) & 31
	case vmObject, vmArray, vmCore, vmDirect:
		return int(uint32(value.word >> vmValueSizeShift))
	}
	return value.size()
}

type vmCoreKind uint8

const (
	vmCoreNode vmCoreKind = iota + 1
	vmCoreNodes
	vmCoreTool
	vmCoreTools
)

func vmCoreReference(kind vmCoreKind, pointer unsafe.Pointer, size int) vmVal {
	return vmVal{ref: pointer, word: uint64(kind)<<40 | uint64(size)<<vmValueSizeShift | uint64(vmCore)}
}

func (value vmVal) coreKind() vmCoreKind { return vmCoreKind(value.word >> 40) }

func (value vmVal) boolValue() (bool, error) {
	switch value.tag() {
	case vmTrue:
		return true, nil
	case vmFalse:
		return false, nil
	case vmSpan:
		return readBoolean(Value{raw: value.raw})
	default:
		return false, fmt.Errorf("expected a boolean")
	}
}

func (value vmVal) stringValue() (string, error) {
	switch value.tag() {
	case vmText:
		return value.raw, nil
	case vmSpan:
		text, _, err := readJSONText(Value{raw: value.raw}, borrowedJSONText)
		return text, err
	default:
		return "", fmt.Errorf("expected a string")
	}
}

func (value vmVal) scalarOutput() JSONOutput {
	switch value.tag() {
	case vmSpan:
		return JSONOutput{value: Value{raw: value.raw}, rawOrigin: documentRawOrigin(value.word>>4) & 3,
			embeddedRoot: value.word&(1<<6) != 0, leafFacts: (*documentLeafFacts)(value.ref)}
	case vmTree:
		return JSONOutput{node: (*jsonOutputNode)(value.ref)}
	case vmNull:
		return JSONLeaf(Value{raw: "null"})
	case vmTrue, vmFalse:
		return JSONLeaf(coreBoolean(value.tag() == vmTrue))
	case vmInteger:
		return JSONLeaf(coreInteger(int64(value.word) >> 9))
	case vmText:
		return JSONLeaf(StringValue(value.raw))
	case vmOmit:
		return JSONOutput{}
	default:
		panic("VM container needs its invocation tape")
	}
}
