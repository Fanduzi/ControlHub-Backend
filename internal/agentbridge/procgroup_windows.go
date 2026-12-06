//go:build windows

package agentbridge

import (
	"context"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	leaderExitWatcherAvailable = true

	jobObjectExtendedLimitInformationClass = 9
	jobObjectLimitKillOnJobClose           = 0x00002000
	processSetQuota                        = 0x0100
	processTerminate                       = 0x0001
)

var (
	kernel32DLL                  = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = kernel32DLL.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32DLL.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32DLL.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = kernel32DLL.NewProc("TerminateJobObject")

	winChildJobsMu sync.Mutex
	winChildJobs   = make(map[*exec.Cmd]syscall.Handle)
)

// Win32 JOBOBJECT_BASIC_LIMIT_INFORMATION (winnt.h).
type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

// Win32 JOBOBJECT_EXTENDED_LIMIT_INFORMATION (winnt.h):
// 112 bytes on 32-bit Windows (IoInfo at offset 48),
// 144 bytes on 64-bit Windows (IoInfo at offset 64).
// On 32-bit Windows (windows/386), MSVC aligns LARGE_INTEGER to 8 bytes so
// BasicLimitInformation is 48 bytes; Go aligns int64 to 4 bytes on 386 (44
// bytes), so the non-trailing pad32 field supplies 4 bytes on 32-bit targets
// and 0 bytes on 64-bit targets without triggering Go's trailing-zero-field pad.
type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	pad32                 [8 - unsafe.Sizeof(uintptr(0))]byte
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// Compile-time Win32 ABI size and offset verification across 32-bit and 64-bit targets.
const (
	expectedWinJobExtInfoSize  = 112 + (unsafe.Sizeof(uintptr(0))/8)*32
	expectedWinJobIoInfoOffset = 48 + (unsafe.Sizeof(uintptr(0))/8)*16
)

var (
	_ [expectedWinJobExtInfoSize - unsafe.Sizeof(jobObjectExtendedLimitInformation{})]byte
	_ [unsafe.Sizeof(jobObjectExtendedLimitInformation{}) - expectedWinJobExtInfoSize]byte
	_ [expectedWinJobIoInfoOffset - unsafe.Offsetof(jobObjectExtendedLimitInformation{}.IoInfo)]byte
	_ [unsafe.Offsetof(jobObjectExtendedLimitInformation{}.IoInfo) - expectedWinJobIoInfoOffset]byte
)

// configureChildProcessGroup is a no-op before Start on Windows; process-tree
// containment is attached via a Job Object right after cmd.Start().
func configureChildProcessGroup(_ *exec.Cmd) {}

func createKillOnCloseJob() (syscall.Handle, error) {
	r1, _, err := procCreateJobObjectW.Call(0, 0)
	if r1 == 0 {
		return 0, err
	}
	job := syscall.Handle(r1)
	var info jobObjectExtendedLimitInformation
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	ok, _, sErr := procSetInformationJobObject.Call(
		uintptr(job),
		uintptr(jobObjectExtendedLimitInformationClass),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if ok == 0 {
		_ = syscall.CloseHandle(job)
		return 0, sErr
	}
	return job, nil
}

// attachChildProcessGroup assigns a newly started Windows child process to a
// dedicated Job Object configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so
// teardown terminates the child and all ordinary descendants (including MCP
// helper servers). If host OS policy forbids job assignment (e.g. restricted
// non-nested job environments), it closes the job handle and falls back
// gracefully to direct process termination.
func attachChildProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	job, err := createKillOnCloseJob()
	if err != nil {
		return
	}
	procHandle, err := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = syscall.CloseHandle(job)
		return
	}
	r1, _, _ := procAssignProcessToJobObject.Call(uintptr(job), uintptr(procHandle))
	_ = syscall.CloseHandle(procHandle)
	if r1 == 0 {
		_ = syscall.CloseHandle(job)
		return
	}
	winChildJobsMu.Lock()
	winChildJobs[cmd] = job
	winChildJobsMu.Unlock()
}

func takeChildJob(cmd *exec.Cmd) (syscall.Handle, bool) {
	if cmd == nil {
		return 0, false
	}
	winChildJobsMu.Lock()
	job, ok := winChildJobs[cmd]
	if ok {
		delete(winChildJobs, cmd)
	}
	winChildJobsMu.Unlock()
	return job, ok
}

// releaseChildProcessGroup closes any Job Object handle associated with cmd so
// kernel handles never leak on normal exit paths (and KILL_ON_JOB_CLOSE cleans
// up any remaining ordinary descendants).
func releaseChildProcessGroup(cmd *exec.Cmd) {
	if job, ok := takeChildJob(cmd); ok && job != 0 {
		_ = syscall.CloseHandle(job)
	}
}

func terminateWindowsChild(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if job, ok := takeChildJob(cmd); ok && job != 0 {
		r1, _, _ := procTerminateJobObject.Call(uintptr(job), 1)
		_ = syscall.CloseHandle(job)
		if r1 == 0 && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// startLeaderExitWatcher monitors child pid for exit (without reaping it) using
// a SYNCHRONIZE process handle and bounded WaitForSingleObject polling.
// cmd.Wait() continues to own reaping the child process.
func startLeaderExitWatcher(pid int) (exitedCh <-chan bool, stop func(), supported bool) {
	if pid <= 0 {
		return nil, func() {}, false
	}

	handle, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return nil, func() {}, false
	}

	ch := make(chan bool, 1)
	stopCh := make(chan struct{})
	done := make(chan struct{})
	var stopOnce sync.Once

	go func() {
		defer close(done)
		defer close(ch)
		defer func() { _ = syscall.CloseHandle(handle) }()

		for {
			select {
			case <-stopCh:
				ch <- false
				return
			default:
			}
			event, wErr := syscall.WaitForSingleObject(handle, 50)
			if wErr != nil {
				ch <- false
				return
			}
			if event == syscall.WAIT_OBJECT_0 {
				select {
				case <-stopCh:
					ch <- false
				default:
					ch <- true
				}
				return
			}
			if event != syscall.WAIT_TIMEOUT {
				ch <- false
				return
			}
		}
	}()

	stopFn := func() {
		stopOnce.Do(func() { close(stopCh) })
		<-done
	}
	return ch, stopFn, true
}

// terminateAndReapChild terminates the child's Job Object (killing the direct
// child and all ordinary descendants, falling back to Process.Kill() if job
// assignment was unavailable) and reaps the direct child via cmd.Wait().
func terminateAndReapChild(_ context.Context, cmd *exec.Cmd, _ time.Duration) error {
	if cmd == nil {
		return nil
	}
	terminateWindowsChild(cmd)
	return cmd.Wait()
}

// runCapabilityProbe executes `<binPath> --print-capabilities` inside a Windows
// Job Object with an explicit stdout os.Pipe and terminates the entire process
// tree on ctx cancellation/timeout or probe exit.
func runCapabilityProbe(ctx context.Context, binPath string, env []string, maxBytes int) ([]byte, error) {
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(binPath, "--print-capabilities")
	cmd.Env = env
	cmd.Stdout = stdoutWrite

	if err := cmd.Start(); err != nil {
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, err
	}
	attachChildProcessGroup(cmd)
	defer releaseChildProcessGroup(cmd)
	_ = stdoutWrite.Close()

	type readRes struct {
		data []byte
		err  error
	}
	readCh := make(chan readRes, 1)
	go func() {
		data, rErr := io.ReadAll(io.LimitReader(stdoutRead, int64(maxBytes)+1))
		if rErr == nil && len(data) > maxBytes {
			rErr = errCapabilityProbeOverflow
			data = nil
		}
		_ = stdoutRead.Close()
		readCh <- readRes{data: data, err: rErr}
	}()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var out readRes
	var waitErr error
	gotRead := false
	gotWait := false
	for !gotRead || !gotWait {
		select {
		case res := <-readCh:
			out = res
			gotRead = true
			readCh = nil
		case wErr := <-waitCh:
			waitErr = wErr
			gotWait = true
			waitCh = nil
		case <-ctx.Done():
			terminateWindowsChild(cmd)
			_ = stdoutRead.Close()
			if waitCh != nil {
				<-waitCh
			}
			if readCh != nil {
				<-readCh
			}
			return nil, ctx.Err()
		}
	}

	if waitErr != nil {
		return nil, waitErr
	}
	if out.err != nil {
		return nil, out.err
	}
	return out.data, nil
}
