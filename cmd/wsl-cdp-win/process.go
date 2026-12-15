//go:build windows

package main

import (
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

const (
	th32csSnapProcess              = 0x00000002
	processTerminate               = 0x0001
	processQueryLimitedInformation = 0x1000
	processCommandLineInformation  = 60
	statusInfoLengthMismatch       = 0xC0000004
)

type processEntry32W struct {
	Size            uint32
	Usage           uint32
	ProcessID       uint32
	DefaultHeapID   uintptr
	ModuleID        uint32
	Threads         uint32
	ParentProcessID uint32
	PriClassBase    int32
	Flags           uint32
	ExeFile         [260]uint16
}

type unicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

var (
	procCreateToolhelp32Snapshot  = kernel32.NewProc("CreateToolhelp32Snapshot")
	procProcess32FirstW           = kernel32.NewProc("Process32FirstW")
	procProcess32NextW            = kernel32.NewProc("Process32NextW")
	procOpenProcess               = kernel32.NewProc("OpenProcess")
	procTerminateProcess          = kernel32.NewProc("TerminateProcess")
	ntdll                         = syscall.NewLazyDLL("ntdll.dll")
	procNtQueryInformationProcess = ntdll.NewProc("NtQueryInformationProcess")
)

func terminateEdgeProcesses(dataDir string) (int, error) {
	snap, _, err := procCreateToolhelp32Snapshot.Call(th32csSnapProcess, 0)
	if snap == 0 || snap == ^uintptr(0) {
		return 0, err
	}
	defer procCloseHandle.Call(snap)

	var entry processEntry32W
	entry.Size = uint32(unsafe.Sizeof(entry))
	ok, _, err := procProcess32FirstW.Call(snap, uintptr(unsafe.Pointer(&entry)))
	if ok == 0 {
		return 0, err
	}

	needle := strings.ToLower(dataDir)
	matched := 0
	for {
		name := syscall.UTF16ToString(entry.ExeFile[:])
		if strings.EqualFold(name, "msedge.exe") {
			if cmdline, err := queryCommandLine(entry.ProcessID); err == nil &&
				strings.Contains(strings.ToLower(cmdline), needle) {
				if terminateProcess(entry.ProcessID) {
					matched++
				}
			}
		}
		ok, _, _ = procProcess32NextW.Call(snap, uintptr(unsafe.Pointer(&entry)))
		if ok == 0 {
			break
		}
	}
	return matched, nil
}

func queryCommandLine(pid uint32) (string, error) {
	h, _, err := procOpenProcess.Call(processQueryLimitedInformation, 0, uintptr(pid))
	if h == 0 {
		return "", err
	}
	defer procCloseHandle.Call(h)

	var needed uint32
	status, _, _ := procNtQueryInformationProcess.Call(
		h, processCommandLineInformation, 0, 0, uintptr(unsafe.Pointer(&needed)))
	if uint32(status) != statusInfoLengthMismatch || needed == 0 {
		needed = 4096
	}
	buf := make([]uint16, (needed+32)/2)
	status, _, _ = procNtQueryInformationProcess.Call(
		h,
		processCommandLineInformation,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)*2),
		uintptr(unsafe.Pointer(&needed)),
	)
	if uint32(status) != 0 {
		return "", fmt.Errorf("NtQueryInformationProcess status 0x%x", uint32(status))
	}
	us := (*unicodeString)(unsafe.Pointer(&buf[0]))
	if us.Length == 0 || us.Buffer == nil {
		return "", nil
	}
	return syscall.UTF16ToString(unsafe.Slice(us.Buffer, int(us.Length)/2)), nil
}

func terminateProcess(pid uint32) bool {
	h, _, _ := procOpenProcess.Call(processTerminate, 0, uintptr(pid))
	if h == 0 {
		return false
	}
	defer procCloseHandle.Call(h)
	r, _, _ := procTerminateProcess.Call(h, 1)
	return r != 0
}
