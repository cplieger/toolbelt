//go:build !mips && !mipsle && !mips64 && !mips64le

package toolbelt

// kernelSigaction is the kernel's struct sigaction for rt_sigaction(2). The
// ports without SA_RESTORER (riscv64, loong64) put sa_mask where restorer
// is; handler and flags sit at the same offsets on every port this covers.
// mips puts flags first and swaps siginfo's si_code with si_errno; it has no
// file, so it fails to build rather than misreads either.
type kernelSigaction struct {
	handler  uintptr
	flags    uintptr
	restorer uintptr
	mask     uint64
}

// childInfo is the kernel's 128-byte siginfo_t as waitid(2) fills it.
type childInfo struct {
	_    [2]int32 // si_signo, si_errno
	code int32
	_    [116]byte
}

const (
	cldExited = 1 // CLD_EXITED
	cldKilled = 2 // CLD_KILLED
	cldDumped = 3 // CLD_DUMPED
)

const (
	saNoCldWait = 0x2 // SA_NOCLDWAIT
	sigsetSize  = 8   // sizeof(sigset_t), _NSIG 64
)
