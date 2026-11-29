package vm

type Opcode uint8

const (
	OpReturn Opcode = iota
	OpCall
	OpChargeEntry
	OpLoadConst
	OpLoadOmit
	OpRead
	OpCheckResult
	OpJump
	OpJumpIfFalse
	OpChoose
	OpEnum
	OpBindEnter
	OpBindExit
	OpBorrowEnter
	OpBorrowExit
	OpInputEnter
	OpInputExit
	OpIndexEnter
	OpIndexExit
	OpVisitEnter
	OpVisitExit
	OpSkipIfNativeDisabled
	OpRequireNativeTarget
	OpQueryRequestObject
	OpExists
	OpPresent
	OpNot
	OpEqual
	OpLength
	OpObjectBegin
	OpObjectField
	OpObjectEnd
	OpArrayBegin
	OpArrayItem
	OpArrayEnd
	OpLoopBegin
	OpLoopStep
	OpLoopAccept
	OpUnary
	OpOperandsBegin
	OpOperandsAdd
	OpOperandsEnd
	OpJoinArray
	OpProjection
	OpRemember
	OpPointerBegin
	OpPointerAppend
	OpPointerEnd
	OpFromEntries
	OpStreamEffect
	OpStreamEffectOpen
	OpStreamEffectClose
	OpIndexValues
	OpIndexSize
	OpItemIndex
	OpIsCarrier
	OpLeafField
	OpLeafItem
	OpLeafBranch
	OpChargeLeaf
	OpEqualLeaves
	OpLeafCall
	OpCallEqualLeaves
	OpEqualLeavesBranch
	OpCallLeafExists
	OpCallLeafPresent
	OpLeafExistsBranch
	OpLeafPresentBranch
	OpCallNotEqualLeaves
	OpNotEqualLeavesBranch
)

type Instr struct {
	Op Opcode
	A  uint8
	B  uint8
	K  uint32
}

type Choice struct {
	Key, Target uint32
}

type Span struct {
	Start, End uint32
}

type Path struct {
	Parent, Suffix, Length uint32
}

type Entry struct {
	PC, Path, Operand uint32
	metadata          uint32
}

const entryAuxiliary = 1 << 29

func MakeEntry(pc, path, operand uint32, flags uint16, operation, source, field, rootReads, itemReads uint8, auxiliary bool) Entry {
	if flags >= 1<<10 || operation >= 1<<7 || source >= 1<<3 || field >= 1<<5 || rootReads >= 1<<2 || itemReads >= 1<<2 {
		panic("document VM entry fields exceed their encoding")
	}
	metadata := uint32(flags) | uint32(operation)<<10 | uint32(source)<<17 | uint32(field)<<20 | uint32(rootReads)<<25 | uint32(itemReads)<<27
	if auxiliary {
		metadata |= entryAuxiliary
	}
	return Entry{PC: pc, Path: path, Operand: operand, metadata: metadata}
}

func (entry Entry) Flags() uint16       { return uint16(entry.metadata & 1023) }
func (entry Entry) Operation() uint8    { return uint8(entry.metadata>>10) & 127 }
func (entry Entry) Source() uint8       { return uint8(entry.metadata>>17) & 7 }
func (entry Entry) RequestField() uint8 { return uint8(entry.metadata>>20) & 31 }
func (entry Entry) RootReads() uint8    { return uint8(entry.metadata>>25) & 3 }
func (entry Entry) ItemReads() uint8    { return uint8(entry.metadata>>27) & 3 }
func (entry Entry) HasAuxiliary() bool  { return entry.metadata&entryAuxiliary != 0 }

type ChooseTable struct {
	Choices Span
	Default uint32
}

type Program struct {
	Code     []uint32
	Entries  []Entry
	Texts    []string
	Paths    []Path
	Pointers []Span
	Segments []string
	Choose   []ChooseTable
	Choices  []Choice
	wide     map[uint32]uint32
}

const (
	instructionAddressShift = 11
	instructionWide         = uint32(1 << 31)
)

func (program *Program) HasWide() bool { return len(program.wide) != 0 }

func (program *Program) Instruction(pc uint32) Instr {
	word := program.Code[pc]
	address := word >> instructionAddressShift
	if word&instructionWide != 0 {
		address = program.wide[pc]
	}
	return Instr{Op: Opcode(word & 127), A: uint8(word>>7) & 3, B: uint8(word>>9) & 3, K: address}
}

func (program *Program) AppendInstruction(instruction Instr) uint32 {
	pc := uint32(len(program.Code))
	program.Code = append(program.Code, 0)
	program.SetInstruction(pc, instruction)
	return pc
}

func (program *Program) SetInstruction(pc uint32, instruction Instr) {
	if instruction.Op > 127 || instruction.A > 3 || instruction.B > 3 {
		panic("document VM instruction fields exceed their encoding")
	}
	word := uint32(instruction.Op) | uint32(instruction.A)<<7 | uint32(instruction.B)<<9
	if instruction.K >= instructionWide>>instructionAddressShift {
		word |= instructionWide
		if program.wide == nil {
			program.wide = make(map[uint32]uint32)
		}
		program.wide[pc] = instruction.K
	} else {
		if program.Code[pc]&instructionWide != 0 {
			delete(program.wide, pc)
		}
		word |= instruction.K << instructionAddressShift
	}
	program.Code[pc] = word
}
