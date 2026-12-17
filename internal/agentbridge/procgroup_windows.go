//go:build windows

package agentbridge

import (
	"context"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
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

// Win32 JOBOBJECT_EXTENDED_LIMIT_INFORMATION (112 bytes on 386, 144 bytes on amd64).
type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	pad32                 [8 - unsafe.Sizeof(uintptr(0))]byte
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// Compile-time ABI size and offset check for both windows/386 and windows/amd64.
const (
	ptrIs64                    = unsafe.Sizeof(uintptr(0)) / 8
	expectedWinJobExtInfoSize  = 112 + ptrIs64*32
	expectedWinJobIoInfoOffset = 48 + ptrIs64*16
)

var (
	_ [expectedWinJobExtInfoSize - unsafe.Sizeof(jobObjectExtendedLimitInformation{})]byte
	_ [unsafe.Sizeof(jobObjectExtendedLimitInformation{}) - expectedWinJobExtInfoSize]byte
	_ [expectedWinJobIoInfoOffset - unsafe.Offsetof(jobObjectExtendedLimitInformation{}.IoInfo)]byte
	_ [unsafe.Offsetof(jobObjectExtendedLimitInformation{}.IoInfo) - expectedWinJobIoInfoOffset]byte
)

func configureChildProcessGroup(_ *exec.Cmd) {}

// attachChildProcessGroup assigns a started Windows child process to a Job Object
// configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so descendants terminate together.
func attachChildProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return nil
	}
	r1, _, err := procCreateJobObjectW.Call(0, 0)
	if r1 == 0 {
		return fmt.Errorf("create windows job object: %w", err)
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
		return fmt.Errorf("configure windows job object: %w", sErr)
	}

	procHandle, err := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = syscall.CloseHandle(job)
		return fmt.Errorf("open child process for job assignment: %w", err)
	}
	assigned, _, aErr := procAssignProcessToJobObject.Call(uintptr(job), uintptr(procHandle))
	_ = syscall.CloseHandle(procHandle)
	if assigned == 0 {
		_ = syscall.CloseHandle(job)
		return fmt.Errorf("assign child process to job object: %w", aErr)
	}

	winChildJobsMu.Lock()
	winChildJobs[cmd] = job
	winChildJobsMu.Unlock()
	return nil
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

func releaseChildProcessGroup(cmd *exec.Cmd) {
	if job, ok := takeChildJob(cmd); ok && job != 0 {
		_ = syscall.CloseHandle(job)
	}
}

func killChildProcessGroup(cmd *exec.Cmd) {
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

func terminateAndReapChild(_ context.Context, cmd *exec.Cmd, _ time.Duration) error {
	if cmd == nil {
		return nil
	}
	if job, ok := takeChildJob(cmd); ok && job != 0 {
		r1, _, _ := procTerminateJobObject.Call(uintptr(job), 1)
		_ = syscall.CloseHandle(job)
		if r1 == 0 && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	} else if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return cmd.Wait()
}
