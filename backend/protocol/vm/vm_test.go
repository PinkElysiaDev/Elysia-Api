package vm

import "testing"

func TestProgramEncodingAndLookup(t *testing.T) {
	var p Program
	pc0 := p.AppendInstruction(Instr{Op: OpLoadConst, A: 1, B: 2, K: 42})
	pc1 := p.AppendInstruction(Instr{Op: OpReturn, K: 1 << 22})
	if pc0 != 0 || pc1 != 1 || len(p.Code) != 2 || !p.HasWide() {
		t.Fatalf("unexpected program state: len=%d wide=%v", len(p.Code), p.HasWide())
	}
	if got := p.Instruction(pc0); got.Op != OpLoadConst || got.A != 1 || got.B != 2 || got.K != 42 {
		t.Fatalf("unexpected ins 0: %+v", got)
	}
	if got := p.Instruction(pc1); got.Op != OpReturn || got.K != 1<<22 {
		t.Fatalf("unexpected wide ins 1: %+v", got)
	}
}
