package gitexec

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// limitData is true because Linux counts only private writable mappings
// toward RLIMIT_DATA, so git's read-only pack mmaps don't count.
const limitData = true

// restrict installs the seccomp filter and then the Landlock domain.
func (s *sandbox) restrict() error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("git-sandbox: no_new_privs: %w", err)
	}
	if err := installSeccomp(); err != nil {
		return fmt.Errorf("git-sandbox: seccomp: %w", err)
	}
	if err := s.landlock(); err != nil {
		return fmt.Errorf("git-sandbox: landlock: %w", err)
	}
	return nil
}

// Offsets into struct seccomp_data. The architectures margit-store builds for
// are little-endian, so the low half of args[0] comes first.
const (
	seccompNr   = 0
	seccompArch = 4
	seccompArg0 = 16
)

// x32Bit marks an x32 syscall number on amd64.
const x32Bit = 0x40000000

// seccomp targets for a jump.
const (
	next = iota
	allow
	eperm
	kill
)

type insn struct {
	code   uint16
	k      uint32
	jt, jf int
}

// installSeccomp kills a syscall from a foreign architecture or the x32 ABI.
// It fails socket() for families other than AF_UNIX with EPERM, and also
// io_uring_setup, setsid and setpgid. A process that left git's process group would
// outlive the kill that ends the command, and keep its access after the
// repository lock is released. See
// docs/adr/0071-git-read-paths-and-process-groups.md.
func installSeccomp() error {
	var arch uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		return fmt.Errorf("unsupported architecture %s", runtime.GOARCH)
	}
	const (
		ld  = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jge = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
	)
	prog := []insn{
		{code: ld, k: seccompArch},
		{code: jeq, k: arch, jt: next, jf: kill},
		{code: ld, k: seccompNr},
	}
	if runtime.GOARCH == "amd64" {
		prog = append(prog, insn{code: jge, k: x32Bit, jt: kill, jf: next})
	}
	prog = append(prog,
		insn{code: jeq, k: unix.SYS_IO_URING_SETUP, jt: eperm, jf: next},
		insn{code: jeq, k: unix.SYS_SETSID, jt: eperm, jf: next},
		insn{code: jeq, k: unix.SYS_SETPGID, jt: eperm, jf: next},
		insn{code: jeq, k: unix.SYS_SOCKET, jt: next, jf: allow},
		insn{code: ld, k: seccompArg0},
		insn{code: jeq, k: unix.AF_UNIX, jt: allow, jf: eperm},
	)

	// The three returns follow the body in the order of the targets.
	ret := map[int]uint32{
		allow: unix.SECCOMP_RET_ALLOW,
		eperm: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM),
		kill:  unix.SECCOMP_RET_KILL_PROCESS,
	}
	filter := make([]unix.SockFilter, 0, len(prog)+len(ret))
	for i, in := range prog {
		offset := func(target int) uint8 {
			if target == next {
				return 0
			}
			return uint8(len(prog) + target - allow - i - 1) // #nosec G115 -- The targets follow prog, which has at most 10 instructions, so the jump is between 0 and 11.
		}
		filter = append(filter, unix.SockFilter{Code: in.code, K: in.k, Jt: offset(in.jt), Jf: offset(in.jf)})
	}
	for _, target := range []int{allow, eperm, kill} {
		filter = append(filter, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: ret[target]})
	}

	fprog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]} // #nosec G115 -- The filter has at most 13 instructions.
	// Flags 0 limits the filter to the calling thread.
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, 0, uintptr(unsafe.Pointer(&fprog))); /* #nosec G103 -- seccomp takes a pointer, and the kernel copies the filter during the call. */ errno != 0 {
		return errno
	}
	return nil
}

// Landlock rights by the ABI version that added them.
const (
	fsABI1 = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM

	// fileRights are the rights a rule on a file, not a directory, may grant.
	fileRights = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE |
		unix.LANDLOCK_ACCESS_FS_IOCTL_DEV | unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX

	readRights  = unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	execRights  = readRights | unix.LANDLOCK_ACCESS_FS_EXECUTE
	writeRights = readRights | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_FILE | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_REFER | unix.LANDLOCK_ACCESS_FS_TRUNCATE
)

// handledFS returns the filesystem rights that Landlock ABI version abi knows.
func handledFS(abi int) uint64 {
	rights := uint64(fsABI1)
	for _, r := range []struct {
		abi    int
		rights uint64
	}{
		{2, unix.LANDLOCK_ACCESS_FS_REFER},
		{3, unix.LANDLOCK_ACCESS_FS_TRUNCATE},
		{5, unix.LANDLOCK_ACCESS_FS_IOCTL_DEV},
		{9, unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX},
	} {
		if abi >= r.abi {
			rights |= r.rights
		}
	}
	return rights
}

// rule allows rights beneath path.
type rule struct {
	path   string
	rights uint64
}

// landlock restricts the thread to the paths git needs.
func (s *sandbox) landlock() error {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return fmt.Errorf("unavailable: %w", errno)
	}
	// ABI 1 has no REFER right and fails every rename between directories,
	// so receive-pack couldn't move the quarantine after the push commits.
	if abi < 2 {
		return fmt.Errorf("ABI %d, need 2 (Linux 5.19)", abi)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}

	handled := handledFS(int(abi))
	attr := unix.LandlockRulesetAttr{Handled_access_fs: handled}
	if abi >= 6 {
		attr.Scoped = unix.LANDLOCK_SCOPE_SIGNAL | unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET
	}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0) // #nosec G103 -- Landlock takes a pointer, and the kernel copies attr during the call.
	if errno != 0 {
		return fmt.Errorf("create ruleset: %w", errno)
	}
	ruleset := int(fd)
	defer unix.Close(ruleset) //nolint:errcheck // execve closes it anyway.

	rules := []rule{
		{"/usr", execRights},
		{"/bin", execRights},
		{"/lib", execRights},
		{"/lib64", execRights},
		{exe, execRights},
		{"/dev/null", unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE},
		// git reads random names for temporary files here when it doesn't use
		// getrandom.
		{"/dev/urandom", unix.LANDLOCK_ACCESS_FS_READ_FILE},
	}
	if s.hooks != "" {
		rules = append(rules,
			rule{s.hooks, execRights},
			// The pre-receive hook connects to the server here.
			rule{filepath.Join(filepath.Dir(filepath.Clean(s.hooks)), "hook.sock"), unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX},
		)
	}
	if s.read != "" {
		rules = append(rules, rule{s.read, readRights})
	}
	if s.write != "" {
		rules = append(rules, rule{s.write, writeRights})
	}
	for _, r := range rules {
		if err := addRule(ruleset, r.path, r.rights&handled); err != nil {
			return err
		}
	}

	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); errno != 0 {
		return fmt.Errorf("restrict self: %w", errno)
	}
	return nil
}

// addRule allows rights beneath path. A missing path gets no rule, which
// denies it. Rights that only apply to directories are dropped for a file.
func addRule(ruleset int, path string, rights uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer unix.Close(fd) //nolint:errcheck // O_PATH, nothing to flush.
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		rights &= fileRights
	}
	if rights == 0 {
		return nil
	}

	attr := unix.LandlockPathBeneathAttr{Allowed_access: rights, Parent_fd: int32(fd)} // #nosec G115 -- The kernel returns a file descriptor as a 32-bit int.
	if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&attr)), 0, 0, 0); /* #nosec G103 -- Landlock takes a pointer, and the kernel copies attr during the call. */ errno != 0 {
		return fmt.Errorf("add rule %s: %w", path, errno)
	}
	return nil
}
