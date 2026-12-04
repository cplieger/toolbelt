//go:build !mips && !mipsle && !mips64 && !mips64le

package toolbelt

// kernelSigaction is the kernel's struct sigaction for rt_sigaction(2). The
// ports without SA_RESTORER (riscv64, loong64) put sa_mask where restorer
// is; handler and flags sit at the same offsets on every port this covers.
// mips puts flags first and has no file, so it fails to build, not misreads.
type kernelSigaction struct {
	handler  uintptr
	flags    uintptr
	restorer uintptr
	mask     uint64
}

const (
	saNoCldWait = 0x2 // SA_NOCLDWAIT
	sigsetSize  = 8   // sizeof(sigset_t), _NSIG 64
)
