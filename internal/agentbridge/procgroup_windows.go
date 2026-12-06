//go:build windows

package agentbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	leaderExitWatcherAvailable = true

	createSuspended                        = 0x00000004
	th32csSnapThread                       = 0x00000004
	threadSuspendResume                    = 0x0002
	invalidHandleValue                     = ^uintptr(0)
	jobObjectExtendedLimitInformationClass = 9
	jobObjectLimitKillOnJobClose           = 0x00002000
	processSetQuota                        = 0x0100
	processTerminate                       = 0x0001

	fileDispositionInfoExClass             = 21
	fileDispositionDelete                  = 0x00000001
	fileDispositionPosixSemantics          = 0x00000002
	fileDispositionIgnoreReadonlyAttribute = 0x00000010

	ntDelete               = 0x00010000
	ntSynchronize          = 0x00100000
	ntFileShareAll         = 0x00000007
	ntFileOpen             = 0x00000001
	ntFileNonDirectoryFile = 0x00000040
	ntFileOpenReparsePoint = 0x00200000
	ntObjCaseInsensitive   = 0x00000040
)

var (
	kernel32DLL                    = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW           = kernel32DLL.NewProc("CreateJobObjectW")
	procSetInformationJobObject    = kernel32DLL.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject   = kernel32DLL.NewProc("AssignProcessToJobObject")
	procTerminateJobObject         = kernel32DLL.NewProc("TerminateJobObject")
	procCreateToolhelp32Snapshot   = kernel32DLL.NewProc("CreateToolhelp32Snapshot")
	procThread32First              = kernel32DLL.NewProc("Thread32First")
	procThread32Next               = kernel32DLL.NewProc("Thread32Next")
	procOpenThread                 = kernel32DLL.NewProc("OpenThread")
	procResumeThread               = kernel32DLL.NewProc("ResumeThread")
	procSetFileInformationByHandle = kernel32DLL.NewProc("SetFileInformationByHandle")

	ntdllDLL         = syscall.NewLazyDLL("ntdll.dll")
	procNtCreateFile = ntdllDLL.NewProc("NtCreateFile")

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

// Win32 THREADENTRY32 (tlhelp32.h): 28 bytes on both 32-bit and 64-bit Windows.
type threadEntry32 struct {
	Size           uint32
	Usage          uint32
	ThreadID       uint32
	OwnerProcessID uint32
	BasePri        int32
	DeltaPri       int32
	Flags          uint32
}

// NT UNICODE_STRING (ntdef.h): 8 bytes on 32-bit, 16 bytes on 64-bit.
type ntUnicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

// NT OBJECT_ATTRIBUTES (ntdef.h): 24 bytes on 32-bit, 48 bytes on 64-bit.
type ntObjectAttributes struct {
	Length                   uint32
	RootDirectory            syscall.Handle
	ObjectName               *ntUnicodeString
	Attributes               uint32
	SecurityDescriptor       uintptr
	SecurityQualityOfService uintptr
}

// NT IO_STATUS_BLOCK (winternl.h): 8 bytes on 32-bit, 16 bytes on 64-bit.
type ntIOStatusBlock struct {
	Status      uintptr
	Information uintptr
}

// Win32 FILE_DISPOSITION_INFO_EX (winbase.h): 4 bytes on both 32-bit and 64-bit.
type fileDispositionInfoEx struct {
	Flags uint32
}

// Compile-time Win32/NT ABI size and offset verification across 32-bit and 64-bit targets.
const (
	ptrIs64                       = unsafe.Sizeof(uintptr(0)) / 8
	expectedWinJobExtInfoSize     = 112 + ptrIs64*32
	expectedWinJobIoInfoOffset    = 48 + ptrIs64*16
	expectedThreadEntry32Size     = 28
	expectedUnicodeStringSize     = 8 + ptrIs64*8
	expectedObjectAttributesSize  = 24 + ptrIs64*24
	expectedIOStatusBlockSize     = 8 + ptrIs64*8
	expectedFileDispositionExSize = 4
)

var (
	_ [expectedWinJobExtInfoSize - unsafe.Sizeof(jobObjectExtendedLimitInformation{})]byte
	_ [unsafe.Sizeof(jobObjectExtendedLimitInformation{}) - expectedWinJobExtInfoSize]byte
	_ [expectedWinJobIoInfoOffset - unsafe.Offsetof(jobObjectExtendedLimitInformation{}.IoInfo)]byte
	_ [unsafe.Offsetof(jobObjectExtendedLimitInformation{}.IoInfo) - expectedWinJobIoInfoOffset]byte
	_ [expectedThreadEntry32Size - unsafe.Sizeof(threadEntry32{})]byte
	_ [unsafe.Sizeof(threadEntry32{}) - expectedThreadEntry32Size]byte
	_ [expectedUnicodeStringSize - unsafe.Sizeof(ntUnicodeString{})]byte
	_ [unsafe.Sizeof(ntUnicodeString{}) - expectedUnicodeStringSize]byte
	_ [expectedObjectAttributesSize - unsafe.Sizeof(ntObjectAttributes{})]byte
	_ [unsafe.Sizeof(ntObjectAttributes{}) - expectedObjectAttributesSize]byte
	_ [expectedIOStatusBlockSize - unsafe.Sizeof(ntIOStatusBlock{})]byte
	_ [unsafe.Sizeof(ntIOStatusBlock{}) - expectedIOStatusBlockSize]byte
	_ [expectedFileDispositionExSize - unsafe.Sizeof(fileDispositionInfoEx{})]byte
	_ [unsafe.Sizeof(fileDispositionInfoEx{}) - expectedFileDispositionExSize]byte
)

// configureChildProcessGroup sets CREATE_SUSPENDED so the child process starts
// with zero instructions executed and zero descendants, allowing
// attachChildProcessGroup to assign it to a KILL_ON_JOB_CLOSE Job Object
// strictly BEFORE resuming its primary thread.
func configureChildProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createSuspended
}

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

func resumeSuspendedProcessThreads(pid uint32) error {
	snap, _, err := procCreateToolhelp32Snapshot.Call(th32csSnapThread, 0)
	if snap == 0 || snap == invalidHandleValue {
		return fmt.Errorf("create thread snapshot: %w", err)
	}
	defer func() { _ = syscall.CloseHandle(syscall.Handle(snap)) }()

	var te threadEntry32
	te.Size = uint32(unsafe.Sizeof(te))
	r1, _, err := procThread32First.Call(snap, uintptr(unsafe.Pointer(&te)))
	if r1 == 0 {
		return fmt.Errorf("enumerate threads: %w", err)
	}

	resumed := 0
	for {
		if te.OwnerProcessID == pid {
			th, _, oErr := procOpenThread.Call(threadSuspendResume, 0, uintptr(te.ThreadID))
			if th == 0 {
				return fmt.Errorf("open child thread %d: %w", te.ThreadID, oErr)
			}
			prevCount, _, rErr := procResumeThread.Call(th)
			_ = syscall.CloseHandle(syscall.Handle(th))
			if uint32(prevCount) == ^uint32(0) {
				return fmt.Errorf("resume child thread %d: %w", te.ThreadID, rErr)
			}
			resumed++
		}
		te.Size = uint32(unsafe.Sizeof(te))
		next, _, _ := procThread32Next.Call(snap, uintptr(unsafe.Pointer(&te)))
		if next == 0 {
			break
		}
	}
	if resumed == 0 {
		return errors.New("no suspended child thread found to resume")
	}
	return nil
}

// attachChildProcessGroup assigns a newly started CREATE_SUSPENDED Windows
// child process to a dedicated Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE strictly BEFORE resuming its primary
// thread, eliminating the launch-time race where a child could spawn
// descendants outside the job. If restricted host OS policy rejects nested job
// assignment, it closes the unused job handle and falls back gracefully to
// direct process termination before resuming. If resuming fails, it kills and
// reaps the suspended process immediately and returns an error.
func attachChildProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return errors.New("missing started child process")
	}
	pid := uint32(cmd.Process.Pid)

	if job, err := createKillOnCloseJob(); err == nil {
		procHandle, oErr := syscall.OpenProcess(processSetQuota|processTerminate, false, pid)
		if oErr == nil {
			r1, _, _ := procAssignProcessToJobObject.Call(uintptr(job), uintptr(procHandle))
			_ = syscall.CloseHandle(procHandle)
			if r1 != 0 {
				winChildJobsMu.Lock()
				winChildJobs[cmd] = job
				winChildJobsMu.Unlock()
			} else {
				_ = syscall.CloseHandle(job)
			}
		} else {
			_ = syscall.CloseHandle(job)
		}
	}

	if err := resumeSuspendedProcessThreads(pid); err != nil {
		terminateWindowsChild(cmd)
		_ = cmd.Wait()
		return err
	}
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

// terminateAndReleaseChildJob terminates all remaining processes inside cmd's
// Job Object and closes the job handle.
func terminateAndReleaseChildJob(cmd *exec.Cmd) {
	if job, ok := takeChildJob(cmd); ok && job != 0 {
		_, _, _ = procTerminateJobObject.Call(uintptr(job), 1)
		_ = syscall.CloseHandle(job)
	}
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

// unlinkConfinedReadOnlyNTFS attempts directory-handle-confined unlink of a
// single entry name inside curRoot via NtCreateFile(RootDirectory,
// FILE_OPEN_REPARSE_POINT|FILE_NON_DIRECTORY_FILE) +
// SetFileInformationByHandle(FileDispositionInfoEx, DELETE|POSIX_SEMANTICS|
// IGNORE_READONLY_ATTRIBUTE), removing read-only files and NTFS hard links
// without ever mutating FILE_ATTRIBUTE_READONLY on shared MFT records.
func unlinkConfinedReadOnlyNTFS(curRoot *os.Root, name string) bool {
	if curRoot == nil || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return false
	}
	df, err := curRoot.Open(".")
	if err != nil {
		return false
	}
	defer func() { _ = df.Close() }()

	utf16Name, err := syscall.UTF16FromString(name)
	if err != nil || len(utf16Name) < 2 {
		return false
	}
	byteLen := (len(utf16Name) - 1) * 2
	if byteLen <= 0 || byteLen > 0xFFFE {
		return false
	}
	uName := ntUnicodeString{
		Length:        uint16(byteLen),
		MaximumLength: uint16(len(utf16Name) * 2),
		Buffer:        &utf16Name[0],
	}
	oa := ntObjectAttributes{
		Length:        uint32(unsafe.Sizeof(ntObjectAttributes{})),
		RootDirectory: syscall.Handle(df.Fd()),
		ObjectName:    &uName,
		Attributes:    ntObjCaseInsensitive,
	}
	var h syscall.Handle
	var iosb ntIOStatusBlock
	status, _, _ := procNtCreateFile.Call(
		uintptr(unsafe.Pointer(&h)),
		uintptr(ntDelete|ntSynchronize),
		uintptr(unsafe.Pointer(&oa)),
		uintptr(unsafe.Pointer(&iosb)),
		0,
		0,
		uintptr(ntFileShareAll),
		uintptr(ntFileOpen),
		uintptr(ntFileOpenReparsePoint|ntFileNonDirectoryFile),
		0,
		0,
	)
	runtime.KeepAlive(utf16Name)
	runtime.KeepAlive(&uName)
	runtime.KeepAlive(&oa)
	runtime.KeepAlive(df)
	if int32(status) < 0 || h == 0 {
		return false
	}
	defer func() { _ = syscall.CloseHandle(h) }()

	disp := fileDispositionInfoEx{
		Flags: fileDispositionDelete | fileDispositionPosixSemantics | fileDispositionIgnoreReadonlyAttribute,
	}
	ok, _, _ := procSetFileInformationByHandle.Call(
		uintptr(h),
		uintptr(fileDispositionInfoExClass),
		uintptr(unsafe.Pointer(&disp)),
		unsafe.Sizeof(disp),
	)
	return ok != 0
}

// removeConfinedRegularFile removes a regular file strictly inside curRoot
// without ever clearing FILE_ATTRIBUTE_READONLY on NTFS hard links (which
// would mutate the external target's shared MFT record).
func removeConfinedRegularFile(curRoot *os.Root, name string) error {
	removeErr := curRoot.Remove(name)
	if removeErr == nil {
		return nil
	}
	if !errors.Is(removeErr, os.ErrPermission) && !errors.Is(removeErr, syscall.ERROR_ACCESS_DENIED) {
		return removeErr
	}
	if unlinkConfinedReadOnlyNTFS(curRoot, name) {
		return nil
	}
	// Fallback for filesystems that do not support FileDispositionInfoEx (e.g.
	// FAT32): only clear FILE_ATTRIBUTE_READONLY when GetFileInformationByHandle
	// confirms a single non-reparse link (NumberOfLinks == 1).
	f, openErr := curRoot.Open(name)
	if openErr != nil {
		return removeErr
	}
	var fi syscall.ByHandleFileInformation
	infoErr := syscall.GetFileInformationByHandle(syscall.Handle(f.Fd()), &fi)
	_ = f.Close()
	if infoErr != nil || fi.NumberOfLinks != 1 || (fi.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return removeErr
	}
	if chmodErr := curRoot.Chmod(name, 0o600); chmodErr != nil {
		return removeErr
	}
	return curRoot.Remove(name)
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
// Job Object (assigned while CREATE_SUSPENDED before resuming) with an explicit
// stdout os.Pipe. As soon as the direct probe leader exits, the Job Object is
// terminated immediately so any descendant holding stdout open cannot stall EOF.
func runCapabilityProbe(ctx context.Context, binPath string, env []string, maxBytes int) ([]byte, error) {
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(binPath, "--print-capabilities")
	cmd.Env = env
	cmd.Stdout = stdoutWrite
	configureChildProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, err
	}
	if err := attachChildProcessGroup(cmd); err != nil {
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return nil, err
	}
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
			// Immediately terminate and close the probe's Job Object so any
			// descendant still holding stdoutWrite open exits right away and
			// readCh hits EOF instead of hanging until ctx.Done().
			terminateAndReleaseChildJob(cmd)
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
