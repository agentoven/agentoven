//go:build linux

package worker

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"
)

// landlockRulesetAttr is the kernel's struct landlock_ruleset_attr, up to the fields this sandbox sets. It is
// declared here rather than taken from golang.org/x/sys, whose field names changed between releases
// (Access_fs in v0.46, Handled_access_fs in v0.49): a module that requires the newer x/sys would otherwise
// fail to compile this package. The size passed to the kernel says how many fields are present.
type landlockRulesetAttr struct {
	handledAccessFS  uint64
	handledAccessNet uint64
}

// Linux confines an inline worker from a launcher in the server's own binary (ADR-0064 part 7.3): the server
// starts itself with a hidden argument; the launcher, between its start and the exec of Python, sets resource
// limits and no-new-privileges, applies a Landlock ruleset (files: read and execute the system and the worker's
// own code and runtime, write the step's folder only; network, on kernels with Landlock network rules: connect to
// the control plane's and the model's ports only) and a seccomp filter (no ptrace, mounts, kernel modules,
// namespaces, keyrings, BPF), then execs. Nothing needs installing: it works in the shipped Alpine image, in an
// unprivileged container. Where the kernel lacks Landlock or its network rules the worker runs with what is
// available, and the server logs it ("governed", not "enforced").

const launcherArg = "__agentoven_worker_sandbox__"

type sandboxConfig struct {
	ReadExec  []string `json:"read_exec"`
	ReadWrite []string `json:"read_write"`
	Ports     []uint64 `json:"ports"`
	CPUSecs   uint64   `json:"cpu_secs"`
	MemBytes  uint64   `json:"mem_bytes"`
	Strict    bool     `json:"strict"`
	Argv      []string `json:"argv"`
}

func platformSandbox() func(job Job, argv []string) ([]string, error) {
	exe, err := os.Executable()
	if err != nil {
		log.Warn().Err(err).Msg("worker: the server's own path is unknown; inline workers run unconfined")
		return nil
	}
	return func(job Job, argv []string) ([]string, error) {
		cfg, err := linuxConfig(job, argv)
		if err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(cfg)
		return []string{exe, launcherArg, base64.RawURLEncoding.EncodeToString(raw)}, nil
	}
}

func linuxConfig(job Job, argv []string) (sandboxConfig, error) {
	cfg := sandboxConfig{Argv: argv, Strict: os.Getenv("AGENTOVEN_WORKER_SANDBOX") == "strict"}
	for _, p := range []string{"/usr", "/lib", "/lib64", "/bin", "/sbin", "/etc", "/opt", "/proc", "/sys/devices/system/cpu"} {
		if _, err := os.Stat(p); err == nil {
			cfg.ReadExec = append(cfg.ReadExec, p)
		}
	}
	// The interpreter's own installation (a virtual environment or a prefix outside /usr).
	if py, err := exec.LookPath(argv[0]); err == nil {
		if real, err := filepath.EvalSymlinks(py); err == nil {
			cfg.ReadExec = append(cfg.ReadExec, filepath.Dir(filepath.Dir(real)))
		}
		cfg.ReadExec = append(cfg.ReadExec, filepath.Dir(filepath.Dir(py)))
	}
	for _, p := range []string{job.CodeDir, job.Env["PYTHONPATH"]} {
		if p != "" {
			cfg.ReadExec = append(cfg.ReadExec, p)
		}
	}
	for _, p := range strings.Split(os.Getenv("AGENTOVEN_WORKER_READ_PATHS"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			cfg.ReadExec = append(cfg.ReadExec, p)
		}
	}
	cfg.ReadWrite = []string{job.Dir, "/dev"}
	for _, raw := range []string{job.Env["AGENTOVEN_URL"], job.Env["AGENTOVEN_MODEL_BASE_URL"]} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			return cfg, fmt.Errorf("sandbox: %q is not an address", raw)
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return cfg, fmt.Errorf("sandbox: port %q", port)
		}
		cfg.Ports = append(cfg.Ports, n)
		_ = net.ParseIP(u.Hostname())
	}
	cfg.CPUSecs = uint64(job.Timeout.Seconds()) + 60
	if mem, err := strconv.ParseUint(os.Getenv("AGENTOVEN_WORKER_MEMORY_MB"), 10, 64); err == nil && mem > 0 {
		cfg.MemBytes = mem << 20
	}
	return cfg, nil
}

// MaybeRunSandboxLauncher is called first thing in the server's main. When the process was started as a worker's
// launcher it confines itself and execs the worker; it never returns then.
func MaybeRunSandboxLauncher() {
	if len(os.Args) < 3 || os.Args[1] != launcherArg {
		return
	}
	runtime.LockOSThread() // Landlock, no-new-privileges and seccomp apply to this thread, which then execs
	raw, err := base64.RawURLEncoding.DecodeString(os.Args[2])
	var cfg sandboxConfig
	if err != nil || json.Unmarshal(raw, &cfg) != nil || len(cfg.Argv) == 0 {
		fmt.Fprintln(os.Stderr, "agentoven sandbox: bad launcher configuration")
		os.Exit(126)
	}
	fail := func(what string, err error) {
		fmt.Fprintf(os.Stderr, "agentoven sandbox: %s: %v\n", what, err)
		os.Exit(126)
	}
	setLimit := func(res int, v uint64) {
		if v > 0 {
			_ = unix.Setrlimit(res, &unix.Rlimit{Cur: v, Max: v})
		}
	}
	setLimit(unix.RLIMIT_CORE, 0)
	setLimit(unix.RLIMIT_CPU, cfg.CPUSecs)
	setLimit(unix.RLIMIT_AS, cfg.MemBytes)
	setLimit(unix.RLIMIT_FSIZE, 1<<30)
	setLimit(unix.RLIMIT_NOFILE, 4096)
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		fail("no-new-privileges", err)
	}
	if level, err := applyLandlock(cfg); err != nil {
		if cfg.Strict {
			fail("landlock", err)
		}
		fmt.Fprintf(os.Stderr, "agentoven sandbox: landlock not applied (%v); the worker is governed, not enforced\n", err)
	} else if level != "" {
		fmt.Fprintf(os.Stderr, "agentoven sandbox: %s\n", level)
	}
	if err := applySeccomp(); err != nil {
		if cfg.Strict {
			fail("seccomp", err)
		}
		fmt.Fprintf(os.Stderr, "agentoven sandbox: seccomp not applied (%v)\n", err)
	}
	path, err := exec.LookPath(cfg.Argv[0])
	if err != nil {
		fail("interpreter", err)
	}
	fail("exec", syscall.Exec(path, cfg.Argv, os.Environ()))
}

const (
	landlockRuleNetPort = 2
	fsABI1              = 0x1fff // EXECUTE ... MAKE_SYM
)

type landlockNetPortAttr struct {
	AllowedAccess uint64
	Port          uint64
}

// applyLandlock confines the files (and, on Landlock ABI 4 and later, the TCP connections) of this thread.
func applyLandlock(cfg sandboxConfig) (string, error) {
	abi, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if e != 0 {
		return "", fmt.Errorf("the kernel has no Landlock (%v)", e)
	}
	fs := uint64(fsABI1)
	if abi >= 2 {
		fs |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		fs |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	if abi >= 5 {
		fs |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	attr := landlockRulesetAttr{handledAccessFS: fs}
	size := uintptr(8)
	netOn := abi >= 4 && len(cfg.Ports) > 0
	if netOn {
		attr.handledAccessNet = unix.LANDLOCK_ACCESS_NET_CONNECT_TCP
		size = 16
	}
	fd, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), size, 0)
	if e != 0 {
		return "", fmt.Errorf("create ruleset: %v", e)
	}
	defer unix.Close(int(fd))
	read := uint64(unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR)
	addPath := func(p string, access uint64) error {
		f, err := unix.Open(p, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil // a path that does not exist grants nothing
		}
		defer unix.Close(f)
		var st unix.Stat_t
		if unix.Fstat(f, &st) == nil && st.Mode&unix.S_IFMT != unix.S_IFDIR {
			access &= unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
		}
		rule := unix.LandlockPathBeneathAttr{Allowed_access: access & fs, Parent_fd: int32(f)}
		if _, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); e != 0 {
			return fmt.Errorf("rule for %s: %v", p, e)
		}
		return nil
	}
	for _, p := range cfg.ReadExec {
		if err := addPath(p, read); err != nil {
			return "", err
		}
	}
	for _, p := range cfg.ReadWrite {
		if err := addPath(p, fs); err != nil {
			return "", err
		}
	}
	if netOn {
		for _, port := range cfg.Ports {
			rule := landlockNetPortAttr{AllowedAccess: unix.LANDLOCK_ACCESS_NET_CONNECT_TCP, Port: port}
			if _, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, landlockRuleNetPort, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); e != 0 {
				return "", fmt.Errorf("network rule for port %d: %v", port, e)
			}
		}
	}
	if _, _, e := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); e != 0 {
		return "", fmt.Errorf("restrict: %v", e)
	}
	if netOn {
		return fmt.Sprintf("landlock ABI %d: files and network (connect to ports %v) confined", abi, cfg.Ports), nil
	}
	return fmt.Sprintf("landlock ABI %d: files confined; the network is not (needs Landlock network rules, kernel 6.7 or later)", abi), nil
}

// blockedSyscalls are refused with EPERM for a worker.
var blockedSyscalls = []uintptr{
	unix.SYS_PTRACE, unix.SYS_MOUNT, unix.SYS_UMOUNT2, unix.SYS_PIVOT_ROOT, unix.SYS_CHROOT,
	unix.SYS_KEXEC_LOAD, unix.SYS_KEXEC_FILE_LOAD, unix.SYS_INIT_MODULE, unix.SYS_FINIT_MODULE, unix.SYS_DELETE_MODULE,
	unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN, unix.SYS_UNSHARE, unix.SYS_SETNS, unix.SYS_KEYCTL, unix.SYS_ADD_KEY,
	unix.SYS_REQUEST_KEY, unix.SYS_SWAPON, unix.SYS_SWAPOFF, unix.SYS_REBOOT, unix.SYS_OPEN_BY_HANDLE_AT,
	unix.SYS_USERFAULTFD, unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV, unix.SYS_FSOPEN, unix.SYS_FSMOUNT,
	unix.SYS_MOVE_MOUNT, unix.SYS_OPEN_TREE,
}

func auditArch() (uint32, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return unix.AUDIT_ARCH_X86_64, true
	case "arm64":
		return unix.AUDIT_ARCH_AARCH64, true
	}
	return 0, false
}

// applySeccomp installs a filter that refuses blockedSyscalls with EPERM and kills a call from another architecture.
func applySeccomp() error {
	arch, ok := auditArch()
	if !ok {
		return fmt.Errorf("no filter for %s", runtime.GOARCH)
	}
	const (
		ldAbsW = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeqK   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		retK   = unix.BPF_RET | unix.BPF_K
	)
	prog := []unix.SockFilter{
		{Code: ldAbsW, K: 4}, // seccomp_data.arch
		{Code: jeqK, Jt: 1, Jf: 0, K: arch},
		{Code: retK, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: ldAbsW, K: 0}, // seccomp_data.nr
	}
	for _, nr := range blockedSyscalls {
		prog = append(prog,
			unix.SockFilter{Code: jeqK, Jt: 0, Jf: 1, K: uint32(nr)},
			unix.SockFilter{Code: retK, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)})
	}
	prog = append(prog, unix.SockFilter{Code: retK, K: unix.SECCOMP_RET_ALLOW})
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	if _, _, e := unix.Syscall(unix.SYS_PRCTL, unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&fprog))); e != 0 {
		return e
	}
	return nil
}
