//go:build windows

package winupdate

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cchRmSessionKey = 32
	cchRmMaxAppName = 255
	cchRmMaxSvcName = 63

	rmMaxListAttempts = 4
	rmMaxProcessCount = 256
)

// Win32 RM_UNIQUE_PROCESS (RestartManager.h).
type rmUniqueProcess struct {
	ProcessID        uint32
	ProcessStartTime windows.Filetime
}

// Win32 RM_PROCESS_INFO (RestartManager.h), 668 bytes with natural 4-byte alignment.
type rmProcessInfo struct {
	Process             rmUniqueProcess
	StrAppName          [cchRmMaxAppName + 1]uint16
	StrServiceShortName [cchRmMaxSvcName + 1]uint16
	ApplicationType     uint32
	AppStatus           uint32
	TSSessionID         uint32
	BRestartable        int32
}

var (
	modRestartManager       = windows.NewLazySystemDLL("rstrtmgr.dll")
	procRmStartSession      = modRestartManager.NewProc("RmStartSession")
	procRmRegisterResources = modRestartManager.NewProc("RmRegisterResources")
	procRmGetList           = modRestartManager.NewProc("RmGetList")
	procRmEndSession        = modRestartManager.NewProc("RmEndSession")
)

// FindLockingProcesses queries the Windows Restart Manager API (RmGetList) for
// processes holding open handles to any file in filePaths.
func FindLockingProcesses(filePaths []string) ([]LockingProcess, error) {
	if len(filePaths) == 0 {
		return nil, nil
	}
	utf16Ptrs := make([]*uint16, 0, len(filePaths))
	for _, raw := range filePaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		ptr, err := windows.UTF16PtrFromString(trimmed)
		if err != nil {
			continue
		}
		utf16Ptrs = append(utf16Ptrs, ptr)
	}
	if len(utf16Ptrs) == 0 {
		return nil, nil
	}
	if err := modRestartManager.Load(); err != nil {
		return nil, fmt.Errorf("load rstrtmgr.dll: %w", err)
	}

	var (
		sessionHandle uint32
		sessionKey    [cchRmSessionKey + 1]uint16
	)
	r1, _, _ := procRmStartSession.Call(
		uintptr(unsafe.Pointer(&sessionHandle)),
		0,
		uintptr(unsafe.Pointer(&sessionKey[0])),
	)
	if r1 != 0 {
		return nil, fmt.Errorf("RmStartSession failed: %w", windows.Errno(r1))
	}
	defer procRmEndSession.Call(uintptr(sessionHandle))

	r1, _, _ = procRmRegisterResources.Call(
		uintptr(sessionHandle),
		uintptr(len(utf16Ptrs)),
		uintptr(unsafe.Pointer(&utf16Ptrs[0])),
		0,
		0,
		0,
		0,
	)
	if r1 != 0 {
		return nil, fmt.Errorf("RmRegisterResources failed: %w", windows.Errno(r1))
	}

	var (
		procInfoNeeded uint32
		procInfo       uint32
		rebootReasons  uint32
		entries        []rmProcessInfo
	)
	for attempt := 0; attempt < rmMaxListAttempts; attempt++ {
		var listPtr uintptr
		if len(entries) > 0 {
			listPtr = uintptr(unsafe.Pointer(&entries[0]))
		}
		procInfo = uint32(len(entries))
		r1, _, _ = procRmGetList.Call(
			uintptr(sessionHandle),
			uintptr(unsafe.Pointer(&procInfoNeeded)),
			uintptr(unsafe.Pointer(&procInfo)),
			listPtr,
			uintptr(unsafe.Pointer(&rebootReasons)),
		)
		if r1 == 0 {
			return normalizeRmProcesses(entries[:procInfo]), nil
		}
		if !errors.Is(windows.Errno(r1), windows.ERROR_MORE_DATA) {
			return nil, fmt.Errorf("RmGetList failed: %w", windows.Errno(r1))
		}
		count := int(procInfoNeeded)
		if count <= 0 {
			return nil, nil
		}
		if count > rmMaxProcessCount {
			count = rmMaxProcessCount
		}
		entries = make([]rmProcessInfo, count)
	}
	return nil, fmt.Errorf("RmGetList exceeded %d buffer growth attempts (needed=%d)", rmMaxListAttempts, procInfoNeeded)
}

func normalizeRmProcesses(raw []rmProcessInfo) []LockingProcess {
	if len(raw) == 0 {
		return nil
	}
	byPID := make(map[uint32]LockingProcess, len(raw))
	for _, entry := range raw {
		pid := entry.Process.ProcessID
		if pid == 0 {
			continue
		}
		proc := LockingProcess{
			PID:         pid,
			AppName:     strings.TrimSpace(windows.UTF16ToString(entry.StrAppName[:])),
			ServiceName: strings.TrimSpace(windows.UTF16ToString(entry.StrServiceShortName[:])),
			AppType:     rmAppTypeName(entry.ApplicationType),
		}
		if prev, exists := byPID[pid]; exists {
			if prev.AppName == "" && proc.AppName != "" {
				prev.AppName = proc.AppName
			}
			if prev.ServiceName == "" && proc.ServiceName != "" {
				prev.ServiceName = proc.ServiceName
			}
			byPID[pid] = prev
			continue
		}
		byPID[pid] = proc
	}
	result := make([]LockingProcess, 0, len(byPID))
	for _, proc := range byPID {
		result = append(result, proc)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].PID < result[j].PID
	})
	return result
}
