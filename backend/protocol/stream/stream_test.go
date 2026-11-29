package stream

import "testing"

func TestTextAndSequenceTrackers(t *testing.T) {
	var tt TextTracker
	tt.Append("hello ")
	delta, err := tt.Snapshot("hello world")
	if err != nil || delta != "world" || tt.Length() != 11 {
		t.Fatalf("unexpected snapshot: delta=%q len=%d err=%v", delta, tt.Length(), err)
	}
	if _, err := tt.Snapshot("goodbye world"); err == nil {
		t.Fatalf("expected error on rewritten prefix")
	}

	seq := NewSequenceTracker(2)
	if ok, err := seq.Accept(1, []byte("a")); err != nil || !ok {
		t.Fatalf("expected accept seq 1: ok=%v err=%v", ok, err)
	}
	if ok, err := seq.Accept(1, []byte("a")); err != nil || ok {
		t.Fatalf("expected dedup seq 1: ok=%v err=%v", ok, err)
	}
	if _, err := seq.Accept(1, []byte("b")); err == nil {
		t.Fatalf("expected conflict on reused seq 1")
	}
	p, s := UnchangedTextEdges("hello world!", "hello there!")
	if p != 6 || s != 1 {
		t.Fatalf("unexpected edges: prefix=%d suffix=%d", p, s)
	}
}
