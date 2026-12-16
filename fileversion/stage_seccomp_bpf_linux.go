//go:build linux && amd64

package fileversion

// bpfBuilder assembles a classic BPF program with labels.
type bpfBuilder struct {
	program []sockFilter
	fixups  []bpfFixup
	labels  []int
}

// bpfFixup is one jump whose target is known only later.
type bpfFixup struct {
	index    int
	equal    int
	notEqual int
}

// emit appends one instruction.
func (b *bpfBuilder) emit(code uint16, k uint32) int {
	b.program = append(b.program, sockFilter{Code: code, K: k})
	return len(b.program) - 1
}

// jump appends a conditional jump with fixed distances.
func (b *bpfBuilder) jump(code uint16, k uint32, jt, jf uint8) {
	index := b.emit(code, k)
	b.program[index].Jt = jt
	b.program[index].Jf = jf
}

// newLabel names a place in the program that a jump can target.
func (b *bpfBuilder) newLabel() int {
	b.labels = append(b.labels, -1)
	return len(b.labels) - 1
}

// mark puts the label at the position the next instruction takes.
func (b *bpfBuilder) mark(label int) {
	b.labels[label] = len(b.program)
}

// jumpBoth appends a conditional jump with two labelled targets.
func (b *bpfBuilder) jumpBoth(code uint16, k uint32, equal, notEqual int) {
	index := b.emit(code, k)
	b.fixups = append(b.fixups, bpfFixup{index: index, equal: equal, notEqual: notEqual})
}

// lastLabel returns the label of the last one that was made.
func (b *bpfBuilder) lastLabel() int {
	return len(b.labels) - 1
}

// jumpSet appends a conditional jump to a label for every number of a
// set. The chain ends in the label that follows it.
func (b *bpfBuilder) jumpSet(numbers []uint32, target int) {
	for _, number := range numbers {
		next := b.newLabel()
		b.jumpBoth(bpfJmpJEQ, number, target, next)
		b.mark(next)
	}
}

// resolve fills the jumps that point at a label.
func (b *bpfBuilder) resolve() []sockFilter {
	for index := range b.fixups {
		fixup := &b.fixups[index]
		equal := b.labels[fixup.equal] - fixup.index - 1
		notEqual := b.labels[fixup.notEqual] - fixup.index - 1
		if equal < 0 || equal > 255 || notEqual < 0 || notEqual > 255 {
			panic("fileversion: the seccomp program jumps out of range")
		}
		b.program[fixup.index].Jt = uint8(equal)
		b.program[fixup.index].Jf = uint8(notEqual)
	}
	return b.program
}
